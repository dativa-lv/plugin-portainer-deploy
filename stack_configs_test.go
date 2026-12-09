// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testStackConfigs = `services:
  app:
    image: app:1.0
    configs:
      - source: app_prompt_v2
        target: prompt
configs:
  app_prompt_v2:
    external: true
  installations_v7.json:
    external: true
  inline:
    file: ./inline.txt
`

// writeStack writes a stack file and the given files of its configs folder, and returns the stack path.
func writeStack(t *testing.T, stack string, configFiles map[string]string) string {
	t.Helper()

	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, stackConfigsDir), 0o700); err != nil {
		t.Fatal(err)
	}

	for name, content := range configFiles {
		if err := os.WriteFile(filepath.Join(dir, stackConfigsDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	path := filepath.Join(dir, "app.yaml")
	if err := os.WriteFile(path, []byte(stack), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func runStackConfigs(t *testing.T, f *fakeConfigPortainer, stackPath string) error {
	t.Helper()

	return runStackConfigsAs(t, f, stackPath, []string{"QA"}, false)
}

func runStackConfigsAs(t *testing.T, f *fakeConfigPortainer, stackPath string, teams []string, public bool) error {
	t.Helper()

	p := &Plugin{Settings: &Settings{StackPath: stackPath, StackConfigs: true}}
	client := newTestClient(t, f.server.Client(), f.server.URL, "primary")
	client.Teams = teams
	client.Public = public

	return p.syncStackConfigs(context.Background(), client, 1)
}

func TestConfigBaseName(t *testing.T) {
	cases := map[string]string{
		"kalps_agent_system_prompt_v6":      "kalps_agent_system_prompt",
		"kalps-issue-description-values-v3": "kalps-issue-description-values",
		"lmtv_pkip_idauth_clients_5":        "lmtv_pkip_idauth_clients_5",
		"installations_v7.json":             "installations.json",
		"installations.json":                "installations.json",
		"pkip_login_favicon":                "pkip_login_favicon",
	}

	for name, want := range cases {
		if got := configBaseName(name); got != want {
			t.Errorf("configBaseName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestSyncStackConfigs_CreatesMissingConfigFromGit(t *testing.T) {
	f := newFakeConfigPortainer(t)
	f.addConfig("cfg-1", "installations_v7.json", "manual", nil, 0)

	stack := writeStack(t, testStackConfigs, map[string]string{"app_prompt.txt": "new prompt"})
	if err := runStackConfigs(t, f, stack); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cfg := f.configByName("app_prompt_v2")
	if cfg == nil || cfg.Data != base64.StdEncoding.EncodeToString([]byte("new prompt")) {
		t.Fatalf("config was not created from the file: %+v", cfg)
	}

	if rc := f.rcUpdates[cfg.RCID]; len(rc.Teams) != 1 || rc.Teams[0] != 7 {
		t.Fatalf("access not applied: %+v", f.rcUpdates)
	}

	if f.configByName("inline") != nil || f.countCalls("POST "+fakeDocker+"/configs/create") != 1 {
		t.Fatalf("only the missing external config must be created: %v", f.mutatingCalls())
	}
}

func TestSyncStackConfigs_ExistingConfigsAreNotTouched(t *testing.T) {
	f := newFakeConfigPortainer(t)
	f.addConfig("cfg-1", "app_prompt_v2", "same", nil, 0)
	f.addConfig("cfg-2", "installations_v7.json", "manual", nil, 0)

	stack := writeStack(t, testStackConfigs, map[string]string{"app_prompt.txt": "same"})
	if err := runStackConfigs(t, f, stack); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if mutations := f.mutatingCalls(); len(mutations) != 0 {
		t.Fatalf("expected no changes, got %v", mutations)
	}
}

func TestSyncStackConfigs_FailsBeforeChanges(t *testing.T) {
	cases := []struct {
		name    string
		files   map[string]string
		wantErr string
	}{
		{
			name:    "changed content without a new version",
			files:   map[string]string{"app_prompt.txt": "changed", "installations.json": "{}"},
			wantErr: "use a new version",
		},
		{
			name:    "config neither in Git nor in Swarm",
			files:   map[string]string{"app_prompt.txt": "same"},
			wantErr: "installations_v7.json: not in Git and not in Swarm",
		},
		{
			name:    "config matches two files",
			files:   map[string]string{"app_prompt.txt": "same", "app_prompt.md": "same", "installations.json": "{}"},
			wantErr: "more than one file",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeConfigPortainer(t)
			f.addConfig("cfg-1", "app_prompt_v2", "same", nil, 0)

			err := runStackConfigs(t, f, writeStack(t, testStackConfigs, tc.files))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}

			if mutations := f.mutatingCalls(); len(mutations) != 0 {
				t.Fatalf("expected no changes, got %v", mutations)
			}
		})
	}
}

func TestCheckStackConfigs(t *testing.T) {
	notInGit := writeStack(t, testStackConfigs, map[string]string{"unused.txt": "x"})
	if err := checkStackConfigs([]loadedStack{{file: notInGit}}, nil); err != nil {
		t.Fatalf("configs that are not in Git must only warn, got %v", err)
	}

	ambiguous := writeStack(t, testStackConfigs, map[string]string{"app_prompt.txt": "x", "app_prompt.md": "x"})
	if err := checkStackConfigs([]loadedStack{{file: ambiguous}}, nil); err == nil {
		t.Fatal("expected an error for a config that matches two files")
	}

	stack := writeStack(t, testStackConfigs, map[string]string{"app_prompt.txt": "x"})
	stacks := []loadedStack{{file: stack}}
	config := filepath.Join(filepath.Dir(stack), stackConfigsDir, "app_prompt.txt")

	if err := checkStackConfigs(stacks, []string{config}); err != nil {
		t.Fatalf("a changed config file without a changed stack file must only warn, got %v", err)
	}
}

func TestChangedFiles(t *testing.T) {
	t.Setenv("CI_PIPELINE_FILES", `["dev/configs/app.txt","dev/app.yaml"]`)

	want := []string{filepath.Join("dev", "configs", "app.txt"), filepath.Join("dev", "app.yaml")}
	if got := changedFiles(); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("changedFiles() = %v, want %v", got, want)
	}

	t.Setenv("CI_PIPELINE_FILES", "")

	if got := changedFiles(); len(got) != 0 {
		t.Fatalf("changedFiles() = %v, want none", got)
	}
}

func TestValidate_StackConfigsNeedsStackPath(t *testing.T) {
	p := &Plugin{Settings: &Settings{
		ServerURL: "http://portainer", APIKey: "key", ServerEnvironment: "primary", StackName: "app", StackConfigs: true,
	}}

	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "stack-configs requires stack-path") {
		t.Fatalf("expected the stack-path error, got %v", err)
	}
}

func TestSyncStackConfigs_Access(t *testing.T) {
	stack := func(t *testing.T) string {
		t.Helper()

		return writeStack(t, testStackConfigs, map[string]string{"app_prompt.txt": "prompt", "installations.json": "{}"})
	}

	t.Run("public", func(t *testing.T) {
		f := newFakeConfigPortainer(t)
		if err := runStackConfigsAs(t, f, stack(t), nil, true); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if rc := f.rcUpdates[f.configByName("app_prompt_v2").RCID]; !rc.Public || rc.Restricted || rc.AdministratorsOnly {
			t.Fatalf("config not public: %+v", rc)
		}
	})

	t.Run("administrators only without teams", func(t *testing.T) {
		f := newFakeConfigPortainer(t)
		if err := runStackConfigsAs(t, f, stack(t), nil, false); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if rc := f.rcUpdates[f.configByName("app_prompt_v2").RCID]; !rc.AdministratorsOnly {
			t.Fatalf("config not administrators only: %+v", rc)
		}
	})

	t.Run("unknown team fails before changes", func(t *testing.T) {
		f := newFakeConfigPortainer(t)

		err := runStackConfigsAs(t, f, stack(t), []string{"DevOps", "Nope"}, false)
		if err == nil || !strings.Contains(err.Error(), "unknown team(s): Nope") {
			t.Fatalf("expected unknown team error, got %v", err)
		}

		if mutations := f.mutatingCalls(); len(mutations) != 0 {
			t.Fatalf("expected no changes, got %v", mutations)
		}
	})

	t.Run("access control created by Portainer is updated", func(t *testing.T) {
		f := newFakeConfigPortainer(t)
		f.createNoRC = true

		if err := runStackConfigs(t, f, stack(t)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if rc := f.rcUpdates[f.configByName("app_prompt_v2").RCID]; !rc.Restricted || len(rc.Teams) != 1 || rc.Teams[0] != 7 {
			t.Fatalf("existing access control not updated for team 7: %+v", f.rcUpdates)
		}
	})
}

func TestSyncStackConfigs_Disabled(t *testing.T) {
	f := newFakeConfigPortainer(t)
	p := &Plugin{Settings: &Settings{StackPath: writeStack(t, testStackConfigs, nil)}}
	client := newTestClient(t, f.server.Client(), f.server.URL, "primary")

	if err := p.syncStackConfigs(context.Background(), client, 1); err != nil || len(f.calls) != 0 {
		t.Fatalf("stack-configs: false must do nothing, got %v, calls %v", err, f.calls)
	}
}

func TestFlags_StackConfigsDisabledByDefault(t *testing.T) {
	p := New("test")

	err := p.App.Run(context.Background(), []string{"plugin", "--images-check", "--stack-path", writeStack(t, "services: {}", nil)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if p.Settings.StackConfigs {
		t.Fatal("stack-configs must be disabled by default")
	}
}

func TestExternalConfigNames_SkipsLegacyExternalName(t *testing.T) {
	stack := writeStack(t, "configs:\n  app:\n    external:\n      name: app_v1\n  other:\n    external: true\n", nil)

	names, err := externalConfigNames(stack)
	if err != nil || len(names) != 1 || names[0] != "other" {
		t.Fatalf("externalConfigNames() = %v, %v, want [other]", names, err)
	}
}
