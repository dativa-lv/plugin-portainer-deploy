// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
)

// configResourceType is the Portainer resource control type of a Swarm config.
const configResourceType = 7

// swarmConfig is the API response shape for Docker Swarm configs, decorated by Portainer.
type swarmConfig struct {
	ID   string `json:"ID"`
	Spec struct {
		Name   string            `json:"Name"`
		Labels map[string]string `json:"Labels"`
		Data   string            `json:"Data"`
	} `json:"Spec"`
	Portainer struct {
		ResourceControl *portainerResourceCtrl `json:"ResourceControl"`
	} `json:"Portainer"`
}

// configTeamIDs resolves the team names to IDs. Unlike stack access, an unknown team is an error,
// so that a typo does not leave the configs to administrators only.
func (c *Client) configTeamIDs(ctx context.Context) ([]int, error) {
	if len(c.Teams) == 0 {
		return nil, nil
	}

	var teams []portainerTeam

	if err := c.getJSON(ctx, c.ServerURL+"/api/teams", &teams); err != nil {
		return nil, fmt.Errorf("failed to list teams: %w", err)
	}

	ids := make([]int, 0, len(c.Teams))

	var unknown []string

	for _, name := range c.Teams {
		index := slices.IndexFunc(teams, func(team portainerTeam) bool { return team.Name == name })
		if index < 0 {
			unknown = append(unknown, name)

			continue
		}

		ids = append(ids, teams[index].ID)
	}

	if len(unknown) > 0 {
		return nil, fmt.Errorf("unknown team(s): %s", strings.Join(unknown, ", "))
	}

	return ids, nil
}

// setConfigAccess sets the Portainer access of a config to public, the teams or administrators only.
func (c *Client) setConfigAccess(ctx context.Context, endpointID int, name string, cfg *swarmConfig, teamIDs []int) error {
	access := resourceControlFor(c.Public, teamIDs)

	if cfg.Portainer.ResourceControl == nil || cfg.Portainer.ResourceControl.ID == 0 {
		payload := map[string]any{
			"resourceID":         cfg.ID,
			"type":               configResourceType,
			"public":             access.Public,
			"administratorsOnly": access.AdministratorsOnly,
			"teams":              access.Teams,
			"users":              []int{},
		}

		err := c.sendJSON(ctx, http.MethodPost, c.ServerURL+"/api/resource_controls", payload, nil, nil)
		if err == nil {
			logConfigAccess(name, access)

			return nil
		}

		// The access control was created in the meantime, e.g. by Portainer when the config was created.
		if !hasStatus(err, http.StatusConflict) {
			return fmt.Errorf("failed to set access for config %q: %w", name, err)
		}

		fresh, freshErr := c.getConfig(ctx, endpointID, name)
		if freshErr != nil || fresh == nil || fresh.Portainer.ResourceControl == nil {
			return fmt.Errorf("failed to set access for config %q: %w", name, err)
		}

		cfg = fresh
	}

	err := c.sendJSON(ctx, http.MethodPut, fmt.Sprintf("%s/api/resource_controls/%d", c.ServerURL, cfg.Portainer.ResourceControl.ID),
		access, nil, nil)
	if err != nil {
		return fmt.Errorf("failed to set access for config %q: %w", name, err)
	}

	logConfigAccess(name, access)

	return nil
}

func logConfigAccess(name string, access ResourceControl) {
	switch {
	case access.Public:
		log.Info().Msgf("Config %s is public", name)
	case access.Restricted:
		log.Info().Msgf("Config %s is restricted to team IDs %v", name, access.Teams)
	default:
		log.Info().Msgf("Config %s is restricted to administrators", name)
	}
}

// getConfig returns the config with exactly the given name, or nil when it does not exist. The
// Docker name filter also matches configs whose name only starts with the given name.
func (c *Client) getConfig(ctx context.Context, endpointID int, name string) (*swarmConfig, error) {
	filters, err := json.Marshal(map[string][]string{"name": {name}}) //nolint:goconst // Docker filter key
	if err != nil {
		return nil, fmt.Errorf("failed to marshal filters: %w", err)
	}

	var configs []swarmConfig

	if err := c.getJSON(ctx, c.dockerURL(endpointID, "/configs?filters="+url.QueryEscape(string(filters))), &configs); err != nil {
		return nil, err
	}

	for i := range configs {
		if configs[i].Spec.Name == name {
			return &configs[i], nil
		}
	}

	return nil, nil
}

func (c *Client) createConfig(ctx context.Context, endpointID int, name string, data []byte, labels map[string]string) (*swarmConfig, error) {
	if labels == nil {
		labels = map[string]string{}
	}

	payload := map[string]any{
		"Name":   name,
		"Labels": labels,
		"Data":   base64.StdEncoding.EncodeToString(data),
	}

	var created swarmConfig

	if err := c.sendJSON(ctx, http.MethodPost, c.dockerURL(endpointID, "/configs/create"), payload, nil, &created); err != nil {
		return nil, err
	}

	return &created, nil
}

// hasStatus reports whether err is a Portainer API error with the given status code.
func hasStatus(err error, code int) bool {
	status, ok := errors.AsType[*statusError](err)

	return ok && status.StatusCode == code
}
