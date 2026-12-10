// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"
)

const stackConfigsDir = "configs"

// configVersion matches the _vN or -vN version at the end of a config name, before an optional extension.
var configVersion = regexp.MustCompile(`[-_]v\d+(\.[A-Za-z0-9]+)?$`)

type stackConfigsFile struct {
	Configs map[string]struct {
		External any    `yaml:"external"`
		Name     string `yaml:"name"`
	} `yaml:"configs"`
}

type newStackConfig struct {
	name string
	file string
	data []byte
}

// configBaseName removes the version: app_v6 -> app, app-v6 -> app, app_v7.json -> app.json.
func configBaseName(name string) string {
	return configVersion.ReplaceAllString(name, "$1")
}

func stackConfigsPath(stackPath string) string {
	return filepath.Join(filepath.Dir(stackPath), stackConfigsDir)
}

// externalConfigNames returns the Swarm names of the stack file's external configs.
func externalConfigNames(stackPath string) ([]string, error) {
	content, err := os.ReadFile(stackPath) //nolint:gosec // G304: the path comes from the pipeline's own workspace
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", stackPath, err)
	}

	var stack stackConfigsFile
	if err := yaml.Unmarshal(content, &stack); err != nil {
		return nil, fmt.Errorf("invalid configs in %s: %w", stackPath, err)
	}

	var names []string

	for key, config := range stack.Configs {
		if _, legacy := config.External.(map[string]any); legacy {
			log.Warn().Msgf("%s: config %s skipped: use external: true with name instead of external.name", stackPath, key)

			continue
		}

		if config.External != true {
			continue
		}

		name := config.Name
		if name == "" {
			name = key
		}

		if strings.Contains(name, "$") {
			log.Warn().Msgf("%s: config %s skipped: contains a variable", stackPath, name)

			continue
		}

		names = append(names, name)
	}

	slices.Sort(names)

	return names, nil
}

// findConfigFile returns the file in dir named like the config without its version, with any
// extension, or "" when there is none.
func findConfigFile(dir, name string) (string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}

	if err != nil {
		return "", fmt.Errorf("failed to list %s: %w", dir, err)
	}

	base := configBaseName(name)

	var matches []string

	for _, entry := range entries {
		file := entry.Name()
		namedLikeConfig := file == base || strings.TrimSuffix(file, filepath.Ext(file)) == base

		if !entry.IsDir() && namedLikeConfig {
			matches = append(matches, filepath.Join(dir, file))
		}
	}

	switch len(matches) {
	case 0:
		return "", nil
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("config %s: more than one file: %s", name, strings.Join(matches, ", "))
	}
}

// syncStackConfigs creates the stack's external configs that are in Git but not in Swarm.
// Existing configs are never changed, and every config is checked before anything is created.
func (p *Plugin) syncStackConfigs(ctx context.Context, client *Client, endpointID int) error {
	if !p.Settings.StackConfigs {
		return nil
	}

	logGroup("Check stack configs")

	names, err := externalConfigNames(p.Settings.StackPath)
	if err != nil {
		return err
	}

	dir := stackConfigsPath(p.Settings.StackPath)

	var (
		missing  []newStackConfig
		problems []error
	)

	for _, name := range names {
		config, err := client.checkStackConfig(ctx, endpointID, dir, name)
		if err != nil {
			problems = append(problems, err)
		} else if config != nil {
			missing = append(missing, *config)
		}
	}

	if len(problems) > 0 {
		return fmt.Errorf("stack configs check failed:\n%w", errors.Join(problems...))
	}

	if len(missing) == 0 {
		return nil
	}

	teamIDs, err := client.configTeamIDs(ctx)
	if err != nil {
		return err
	}

	for _, config := range missing {
		created, err := client.createConfig(ctx, endpointID, config.name, config.data, nil)
		if err != nil {
			return fmt.Errorf("failed to create config %s: %w", config.name, err)
		}

		log.Info().Msgf("Created config %s from %s", config.name, config.file)

		if err := client.setConfigAccess(ctx, endpointID, config.name, created, teamIDs); err != nil {
			return err
		}
	}

	return nil
}

// checkStackConfig returns the config to create, or nil when it already exists.
func (c *Client) checkStackConfig(ctx context.Context, endpointID int, dir, name string) (*newStackConfig, error) {
	file, err := findConfigFile(dir, name)
	if err != nil {
		return nil, err
	}

	existing, err := c.getConfig(ctx, endpointID, name)
	if err != nil {
		return nil, fmt.Errorf("failed to read config %s: %w", name, err)
	}

	if file == "" {
		if existing == nil {
			return nil, fmt.Errorf("config %s: not in Git and not in Swarm", name)
		}

		log.Warn().Msgf("Config %s is not in Git", name)

		return nil, nil
	}

	data, err := os.ReadFile(file) //nolint:gosec // G304: the path comes from the pipeline's own workspace
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", file, err)
	}

	if existing == nil {
		return &newStackConfig{name: name, file: file, data: data}, nil
	}

	oldData, err := base64.StdEncoding.DecodeString(existing.Spec.Data)
	if err != nil {
		return nil, fmt.Errorf("failed to decode config %s: %w", name, err)
	}

	if !bytes.Equal(oldData, data) {
		return nil, fmt.Errorf("config %s: content differs from %s, use a new version", name, file)
	}

	log.Info().Msgf("Config %s matches %s", name, file)

	return nil, nil
}

// changedFiles returns the files changed in the pipeline, as reported by Woodpecker.
func changedFiles() []string {
	var files []string

	_ = json.Unmarshal([]byte(os.Getenv("CI_PIPELINE_FILES")), &files) // empty or unset: nothing changed

	for i, file := range files {
		files[i] = filepath.Clean(filepath.FromSlash(file))
	}

	return files
}

// checkStackConfigs is the check without Portainer: it only warns, except for a config that
// matches more than one file.
func checkStackConfigs(stacks []loadedStack, changed []string) error {
	users := map[string][]string{} // config file -> stack files that use it
	dirs := map[string]bool{}

	var problems []error

	for _, loaded := range stacks {
		names, err := externalConfigNames(loaded.file)
		if err != nil {
			log.Warn().Msgf("skipping configs: %v", err)

			continue
		}

		dir := stackConfigsPath(loaded.file)
		dirs[dir] = true

		for _, name := range names {
			file, err := findConfigFile(dir, name)

			switch {
			case err != nil:
				problems = append(problems, fmt.Errorf("%s: %w", loaded.file, err))
			case file == "":
				log.Warn().Msgf("%s: config %s is not in Git", loaded.file, name)
			default:
				users[file] = append(users[file], filepath.Clean(loaded.file))
			}
		}
	}

	warnUnusedConfigFiles(dirs, users)
	warnChangedWithoutNewVersion(changed, users)

	return errors.Join(problems...)
}

func warnUnusedConfigFiles(dirs map[string]bool, users map[string][]string) {
	for _, dir := range slices.Sorted(maps.Keys(dirs)) {
		entries, _ := os.ReadDir(dir) // no configs folder: nothing to report

		for _, entry := range entries {
			file := filepath.Join(dir, entry.Name())
			if !entry.IsDir() && users[file] == nil {
				log.Warn().Msgf("%s is not used by any stack file", file)
			}
		}
	}
}

func warnChangedWithoutNewVersion(changed []string, users map[string][]string) {
	for _, file := range changed {
		for _, stack := range users[file] {
			if !slices.Contains(changed, stack) {
				log.Warn().Msgf("%s changed: use a new config version in %s", file, stack)
			}
		}
	}
}
