// Package jobstest is a fake Argo for tests.
package jobstest

import (
	"context"
	"maps"
	"sync"

	"github.com/gracefulinfra/relay-api/internal/platform/jobs"
)

// Argo keeps workflows in memory, with the API's create-conflict behaviour.
type Argo struct {
	mu        sync.Mutex
	workflows map[string]jobs.Workflow
	status    map[string]jobs.WorkflowStatus
	creates   int

	// SubmitErr, when set, is returned without creating anything.
	SubmitErr error
	// LoseResponse, when set, is returned after the workflow has been created: the dispatcher cannot tell
	// whether it exists, as when it is killed or the connection drops.
	LoseResponse error
}

// NewArgo returns an empty fake.
func NewArgo() *Argo {
	return &Argo{workflows: map[string]jobs.Workflow{}, status: map[string]jobs.WorkflowStatus{}}
}

// Submit implements jobs.Argo.
func (a *Argo) Submit(_ context.Context, w jobs.Workflow) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.SubmitErr != nil {
		return a.SubmitErr
	}
	if _, ok := a.workflows[w.Name]; ok {
		return jobs.ErrWorkflowExists
	}
	a.workflows[w.Name] = w
	a.status[w.Name] = jobs.WorkflowStatus{Labels: maps.Clone(w.Labels), Phase: "Running", Outputs: map[string]string{}}
	a.creates++
	return a.LoseResponse
}

// Get implements jobs.Argo.
func (a *Argo) Get(_ context.Context, name string) (jobs.WorkflowStatus, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.status[name]
	if !ok {
		return jobs.WorkflowStatus{}, jobs.ErrWorkflowNotFound
	}
	return s, nil
}

// Created is how many workflows were ever created.
func (a *Argo) Created() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.creates
}

// Workflow returns a submitted workflow.
func (a *Argo) Workflow(name string) (jobs.Workflow, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w, ok := a.workflows[name]
	return w, ok
}

// Finish sets a workflow's phase and global outputs.
func (a *Argo) Finish(name, phase, message string, outputs map[string]string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.status[name]
	s.Phase, s.Message, s.Outputs = phase, message, outputs
	a.status[name] = s
}

// Delete removes a workflow, as the TTL controller or an operator would.
func (a *Argo) Delete(name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.workflows, name)
	delete(a.status, name)
}
