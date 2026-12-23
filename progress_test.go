// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()

	previous := log.Logger
	t.Cleanup(func() { log.Logger = previous })

	var output bytes.Buffer
	log.Logger = zerolog.New(zerolog.SyncWriter(&output))

	return &output
}

func testTask(id string, slot int, node, state, desired string) dockerTask {
	return dockerTask{
		ID:           id,
		ServiceID:    "svc1",
		Slot:         slot,
		NodeID:       node,
		DesiredState: desired,
		Status:       dockerTaskStatus{State: state},
	}
}

func testNode(id, hostname string) swarmNode {
	node := swarmNode{ID: id}
	node.Description.Hostname = hostname
	node.Description.Platform.OS = "linux"
	node.Description.Platform.Architecture = "x86_64"

	return node
}

func testReporter() *progressReporter {
	reporter := newProgressReporter(&Client{StackName: "mystack"}, 1)
	reporter.nodes = map[string]swarmNode{
		"n1": testNode("n1", "node1"),
		"n2": testNode("n2", "node2"),
		"n3": testNode("n3", "node3"),
	}

	return reporter
}

func TestProgress_StatusLine(t *testing.T) {
	service := replicatedService("svc1", "mystack_app", 3, "updating")
	tasks := []dockerTask{
		testTask("t3", 3, "", "pending", "running"),
		testTask("t2", 2, "n2", "preparing", "running"),
		testTask("t1", 1, "n1", "running", "running"),
		testTask("old", 2, "n2", "running", "shutdown"),
	}

	reporter := testReporter()
	start := time.Now()
	reporter.describe(context.Background(), service, tasks, start)

	_, line := reporter.describe(context.Background(), service, tasks, start.Add(130*time.Second))

	want := "app 1/3 running (updating); node2 preparing 2m10s; unassigned pending 2m10s"
	if line != want {
		t.Errorf("got  %q\nwant %q", line, want)
	}
}

func TestProgress_ShowsErrorOfPreviousAttempt(t *testing.T) {
	started := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	service := replicatedService("svc1", "mystack_app", 1, "updating")
	service.UpdateStatus.StartedAt = started

	stale := testTask("stale", 1, "n1", "failed", "shutdown")
	stale.CreatedAt = started.Add(-time.Minute)
	stale.Status.Err = "stale error"

	rejected := testTask("rejected", 1, "n3", "rejected", "shutdown")
	rejected.CreatedAt = started.Add(time.Second)
	rejected.Status.Err = "No such image"

	current := testTask("current", 1, "n2", "preparing", "running")

	_, line := testReporter().describe(context.Background(), service, []dockerTask{current, rejected, stale}, time.Now())
	if !strings.Contains(line, "node2 preparing 0s (previous attempt on node3 rejected: No such image)") {
		t.Errorf("unexpected line %q", line)
	}

	_, line = testReporter().describe(context.Background(), service, []dockerTask{current, stale}, time.Now())
	if strings.Contains(line, "stale error") {
		t.Errorf("line shows an error from before the update: %q", line)
	}
}

func TestProgress_PrintsOnChangeAndEveryInterval(t *testing.T) {
	output := captureLog(t)
	reporter := testReporter()
	services := []portainerService{replicatedService("svc1", "mystack_app", 1, "")}
	start := time.Now()

	report := func(state string, after time.Duration) int {
		tasks := []dockerTask{testTask("t1", 1, "n1", state, "running")}
		reporter.report(context.Background(), services, tasks, start.Add(after))

		return strings.Count(output.String(), "\n")
	}

	steps := []struct {
		state string
		after time.Duration
		lines int
	}{
		{"pending", 0, 1},
		{"pending", 5 * time.Second, 1},
		{"preparing", 10 * time.Second, 2},
		{"preparing", 35 * time.Second, 2},
		{"preparing", 40 * time.Second, 3},
		{"running", 45 * time.Second, 3},
	}

	for _, step := range steps {
		if lines := report(step.state, step.after); lines != step.lines {
			t.Errorf("%s after %s: %d lines, want %d", step.state, step.after, lines, step.lines)
		}
	}
}

func TestWaitForStackRunning_StopsWhenUpdateIsPaused(t *testing.T) {
	for _, state := range []string{"paused", "rollback_paused", "rollback_completed"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/services") {
				service := replicatedService("svc1", "mystack_app", 1, state)
				service.UpdateStatus.Message = "update paused due to failure"
				_ = json.NewEncoder(w).Encode([]portainerService{service})

				return
			}

			_, _ = w.Write([]byte("[]"))
		}))

		c := newTestClient(t, srv.Client(), srv.URL, "prod")
		c.StackName = "mystack"

		start := time.Now()
		err := c.WaitForStackRunning(context.Background(), 1, 20*time.Second)
		srv.Close()

		if err == nil || !strings.Contains(err.Error(), "update paused due to failure") {
			t.Errorf("%s: unexpected error %v", state, err)
		}

		if time.Since(start) > 10*time.Second {
			t.Errorf("%s: waited for the timeout", state)
		}
	}
}

func TestWaitForStackRunning_IgnoresTasksBeingStopped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/services") {
			_ = json.NewEncoder(w).Encode([]portainerService{replicatedService("svc1", "mystack_app", 1, "")})

			return
		}

		if strings.HasSuffix(r.URL.Path, "/nodes") {
			http.Error(w, "forbidden", http.StatusForbidden)

			return
		}

		_ = json.NewEncoder(w).Encode([]dockerTask{testTask("old", 1, "n1", "running", "shutdown")})
	}))
	defer srv.Close()

	c := newTestClient(t, srv.Client(), srv.URL, "prod")
	c.StackName = "mystack"

	err := c.WaitForStackRunning(context.Background(), 1, 30*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "0/1 replicas running") {
		t.Fatalf("unexpected error %v", err)
	}
}
