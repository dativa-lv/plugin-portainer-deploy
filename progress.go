// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v5"
	"github.com/rs/zerolog/log"
)

// progressInterval is how often an unchanged status line is printed again.
const progressInterval = 30 * time.Second

const (
	taskStateRunning   = "running"
	taskStatePreparing = "preparing"
	taskStateRejected  = "rejected"
	taskStateFailed    = "failed"
)

// swarmNode is the API response shape for Docker node list entries.
type swarmNode struct {
	ID          string `json:"ID"`
	Description struct {
		Hostname string `json:"Hostname"`
		Platform struct {
			Architecture string `json:"Architecture"`
			OS           string `json:"OS"`
		} `json:"Platform"`
	} `json:"Description"`
}

// progressReporter logs what the services of a stack are waiting for during the running check.
type progressReporter struct {
	client     *Client
	endpointID int
	nodes      map[string]swarmNode
	firstSeen  map[string]time.Time
	printed    map[string]printedStatus
	pulls      *pullFollower // nil when pull-progress is disabled
}

type printedStatus struct {
	summary string
	at      time.Time
}

func newProgressReporter(client *Client, endpointID int) *progressReporter {
	reporter := &progressReporter{
		client:     client,
		endpointID: endpointID,
		firstSeen:  map[string]time.Time{},
		printed:    map[string]printedStatus{},
	}

	if client.PullProgress {
		reporter.pulls = newPullFollower(client, endpointID)
	}

	return reporter
}

// wait blocks until the followed pulls have ended; their context must be cancelled first.
func (r *progressReporter) wait() {
	if r.pulls != nil {
		r.pulls.wait()
	}
}

// report logs one line for each service that is not ready yet, when it changed or progressInterval passed.
func (r *progressReporter) report(ctx context.Context, services []portainerService, tasks []dockerTask, now time.Time) {
	for _, service := range services {
		if service.isJob() || serviceReady(service, tasks) == nil {
			continue
		}

		r.loadNodes(ctx)

		summary, line := r.describe(ctx, service, tasks, now)

		last, seen := r.printed[service.ID]
		if seen && last.summary == summary && now.Sub(last.at) < progressInterval {
			continue
		}

		r.printed[service.ID] = printedStatus{summary: summary, at: now}

		log.Info().Msg(line)
	}
}

// loadNodes lists the nodes once. Without them, tasks are reported by node ID.
func (r *progressReporter) loadNodes(ctx context.Context) {
	if r.nodes != nil {
		return
	}

	r.nodes = map[string]swarmNode{}

	nodes, err := r.client.getNodes(ctx, r.endpointID)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to list Swarm nodes; showing node IDs instead of names")

		return
	}

	for _, node := range nodes {
		r.nodes[node.ID] = node
	}
}

// describe returns the status line of a service, and a summary of it without the parts that change on every poll.
func (r *progressReporter) describe(ctx context.Context, service portainerService, tasks []dockerTask, now time.Time) (string, string) {
	waiting := waitingTasks(service, tasks)
	summary := make([]string, 0, len(waiting)+1)
	line := make([]string, 0, len(waiting)+1)

	header := r.describeReplicas(service, tasks)
	summary = append(summary, header)
	line = append(line, header)

	for _, task := range waiting {
		state := r.nodeName(task.NodeID) + " " + task.Status.State
		elapsed := now.Sub(r.taskFirstSeen(task, now)).Round(time.Second).String()
		problem := r.describeProblem(service, task, tasks)

		summary = append(summary, state+problem)
		line = append(line, state+" "+elapsed+r.pullStatus(ctx, task)+problem)
	}

	return strings.Join(summary, "; "), strings.Join(line, "; ")
}

func (r *progressReporter) describeReplicas(service portainerService, tasks []dockerTask) string {
	name := strings.TrimPrefix(service.Spec.Name, r.client.StackName+"_")
	running := runningTasks(service, tasks)

	text := fmt.Sprintf("%s %d running", name, running)

	// Global services do not report how many replicas they want.
	if desired := service.Spec.Mode.Replicated.Replicas; desired > 0 {
		text = fmt.Sprintf("%s %d/%d running", name, running, desired)
	}

	if state := service.UpdateStatus.State; state != "" && state != "completed" {
		text += " (" + state + ")"
	}

	return text
}

// describeProblem returns the error of the task, or else of the last failed attempt in the same slot.
func (r *progressReporter) describeProblem(service portainerService, task dockerTask, tasks []dockerTask) string {
	if task.Status.Err != "" {
		return ": " + task.Status.Err
	}

	failed := lastFailedAttempt(service, task, tasks)
	if failed == nil {
		return ""
	}

	return fmt.Sprintf(" (previous attempt on %s %s: %s)", r.nodeName(failed.NodeID), failed.Status.State, failed.Status.Err)
}

func (r *progressReporter) pullStatus(ctx context.Context, task dockerTask) string {
	if r.pulls == nil || task.Status.State != taskStatePreparing {
		return ""
	}

	node, found := r.nodes[task.NodeID]
	if !found || node.Description.Hostname == "" || task.Spec.ContainerSpec.Image == "" {
		return ""
	}

	status := r.pulls.follow(ctx, node, task.Spec.ContainerSpec.Image)
	if status == "" {
		return ""
	}

	return ", " + status
}

// taskFirstSeen is measured here because node clocks can differ from the clock of the CI agent.
func (r *progressReporter) taskFirstSeen(task dockerTask, now time.Time) time.Time {
	key := task.ID + "/" + task.Status.State

	if _, seen := r.firstSeen[key]; !seen {
		r.firstSeen[key] = now
	}

	return r.firstSeen[key]
}

func (r *progressReporter) nodeName(nodeID string) string {
	if nodeID == "" {
		return "unassigned"
	}

	if hostname := r.nodes[nodeID].Description.Hostname; hostname != "" {
		return hostname
	}

	return nodeID
}

// serviceReady returns why a service is not ready yet, or nil when it is.
func serviceReady(service portainerService, tasks []dockerTask) error {
	desiredReplicas := service.Spec.Mode.Replicated.Replicas

	if running := runningTasks(service, tasks); running < desiredReplicas {
		return fmt.Errorf("service %s: %d/%d replicas running", service.Spec.Name, running, desiredReplicas)
	}

	if service.UpdateStatus.State != "" && service.UpdateStatus.State != "completed" {
		return fmt.Errorf("service %s: update in progress (state: %s)", service.Spec.Name, service.UpdateStatus.State)
	}

	return nil
}

// updateStopped returns a permanent error when Swarm gave up on updating the service.
func updateStopped(service portainerService) error {
	switch service.UpdateStatus.State {
	case "paused", "rollback_paused", "rollback_completed":
		err := fmt.Errorf("service %s: update stopped (state: %s)", service.Spec.Name, service.UpdateStatus.State)

		if service.UpdateStatus.Message != "" {
			err = fmt.Errorf("%w: %s", err, service.UpdateStatus.Message)
		}

		return backoff.Permanent(err)
	}

	return nil
}

func runningTasks(service portainerService, tasks []dockerTask) int64 {
	var running int64

	for _, task := range tasks {
		if task.ServiceID == service.ID && task.isActive() && task.Status.State == taskStateRunning {
			running++
		}
	}

	return running
}

// waitingTasks returns the tasks of a service that should run but do not yet, in a stable order.
func waitingTasks(service portainerService, tasks []dockerTask) []dockerTask {
	var waiting []dockerTask

	for _, task := range tasks {
		if task.ServiceID == service.ID && task.isActive() && task.Status.State != taskStateRunning {
			waiting = append(waiting, task)
		}
	}

	slices.SortFunc(waiting, func(a, b dockerTask) int {
		return cmp.Or(
			cmp.Compare(a.Slot, b.Slot),
			cmp.Compare(a.NodeID, b.NodeID),
			cmp.Compare(a.ID, b.ID),
		)
	})

	return waiting
}

// lastFailedAttempt returns the newest failed task that the given task replaces, if it belongs to the current update.
func lastFailedAttempt(service portainerService, current dockerTask, tasks []dockerTask) *dockerTask {
	var last *dockerTask

	for _, task := range tasks {
		failed := task.Status.State == taskStateRejected || task.Status.State == taskStateFailed

		if !failed || task.Status.Err == "" || task.isActive() || !task.sameSlot(current) {
			continue
		}

		if task.CreatedAt.Before(service.UpdateStatus.StartedAt) {
			continue
		}

		if last == nil || task.CreatedAt.After(last.CreatedAt) {
			last = &task
		}
	}

	return last
}

// isActive reports whether Swarm still wants the task, rather than keeping it as history.
func (t dockerTask) isActive() bool {
	return t.DesiredState != "shutdown" && t.DesiredState != "remove"
}

// sameSlot reports whether both tasks fill the same place in a service. Global tasks have no slot, only a node.
func (t dockerTask) sameSlot(other dockerTask) bool {
	if t.ServiceID != other.ServiceID || t.Slot != other.Slot {
		return false
	}

	return t.Slot != 0 || t.NodeID == other.NodeID
}

func (c *Client) getNodes(ctx context.Context, endpointID int) ([]swarmNode, error) {
	var nodes []swarmNode

	err := c.getJSON(ctx, c.dockerURL(endpointID, "/nodes"), &nodes)
	if err != nil {
		return nil, err
	}

	return nodes, nil
}

// checkServices returns why a service is not ready yet, or a permanent error when Swarm stopped an update.
func checkServices(services []portainerService, tasks []dockerTask) error {
	var waiting error

	for _, service := range services {
		// Job tasks run to completion instead of staying running. Jobs are checked before the
		// running check: by UpdateStackServices in service-update mode and by WaitForStackJobs
		// in stack deploys.
		if service.isJob() {
			continue
		}

		if err := updateStopped(service); err != nil {
			return err
		}

		if waiting == nil {
			waiting = serviceReady(service, tasks)
		}
	}

	return waiting
}
