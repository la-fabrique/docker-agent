package agui

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"

	"github.com/docker/docker-agent/pkg/permissions"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/toolapproval"
	"github.com/docker/docker-agent/pkg/tools"
)

const (
	// defaultApprovalTTL bounds how long a run waits for its interrupt to be
	// resolved before it is canceled.
	defaultApprovalTTL = time.Hour

	approvalJanitorInterval = time.Minute

	interruptReasonToolCall = "tool_call"

	// grantScope names where an approve-in-context grant applies.
	grantScope = "thread (threadId)"
)

// liveRun is a runtime and the event stream of its run. Whoever holds it owns
// the run: the request streaming it, or the registry while it is parked.
type liveRun struct {
	rt     runner
	sess   *session.Session
	ctx    context.Context //nolint:containedctx // the run's own context, detached from the request
	cancel context.CancelFunc
	events <-chan runtime.Event
	// release frees the thread and the shutdown slot of the run, once.
	release func()
}

func (r *liveRun) cancelAndDrain() {
	r.cancel()
	for range r.events {
	}
	r.release()
}

// parkedRun is a run paused on a tool call that needs approval.
type parkedRun struct {
	*liveRun

	threadID    string
	interruptID string
	call        tools.ToolCall
	// grant is the permission pattern approve-in-context stores; "" disables it.
	grant string
	// pendingCalls are the tool calls of the run that have no result yet.
	pendingCalls []string
	expiresAt    time.Time
}

func (p *parkedRun) interrupt() types.Interrupt {
	responseSchema := toolapproval.ResponseSchema(p.grant, grantScope)
	properties := responseSchema["properties"].(map[string]any)
	// What is validated is what is advertised: no other field is accepted.
	responseSchema["additionalProperties"] = false
	metadata := types.Metadata{
		"toolName": p.call.Function.Name,
		// Raw: the arguments may not decode, and some tools repair and run them.
		"arguments": p.call.Function.Arguments,
	}
	if p.grant != "" {
		properties["grant"] = map[string]any{
			"type":        "string",
			"const":       p.grant,
			"description": "Optional: the permission pattern approve-in-context stores",
		}
		metadata["grant"] = p.grant
		metadata["grantLabel"] = "allow " + permissions.PatternLabel(p.grant) + " in this thread"
	}
	return types.Interrupt{
		ID:             p.interruptID,
		Reason:         interruptReasonToolCall,
		Message:        fmt.Sprintf("Tool %q requires approval", p.call.Function.Name),
		ToolCallID:     p.call.ID,
		ResponseSchema: responseSchema,
		ExpiresAt:      p.expiresAt.UTC().Format(time.RFC3339),
		Metadata:       metadata,
	}
}

// expiredInterrupt remembers an interrupt dropped by the TTL, so a late
// resume is told it expired.
type expiredInterrupt struct {
	id    string
	until time.Time
}

// approvals holds the runs paused on a tool call, keyed by threadId: a thread
// has at most one run. A resume must name the interrupt of that run.
type approvals struct {
	enabled bool
	ttl     time.Duration

	mu      sync.Mutex
	runs    map[string]*parkedRun
	expired map[string]expiredInterrupt
	closed  bool
}

func newApprovals(enabled bool) *approvals {
	return &approvals{
		enabled: enabled,
		ttl:     defaultApprovalTTL,
		runs:    make(map[string]*parkedRun),
		expired: make(map[string]expiredInterrupt),
	}
}

// newParkedRun describes run, paused on call, as a parked run.
func (a *approvals) newParkedRun(ctx context.Context, run *liveRun, threadID string, call tools.ToolCall, pending []string) *parkedRun {
	return &parkedRun{
		liveRun:      run,
		threadID:     threadID,
		interruptID:  "interrupt-" + uuid.NewV4().String(),
		call:         call,
		grant:        permissions.ScopedPermissionPattern(ctx, call),
		pendingCalls: pending,
		expiresAt:    time.Now().Add(a.ttl),
	}
}

// park stores run until its interrupt is resolved. It returns false once the
// server is shutting down: the caller still owns the run.
func (a *approvals) park(run *parkedRun) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return false
	}
	a.runs[run.threadID] = run
	delete(a.expired, run.threadID)
	return true
}

// pending returns the run parked on threadID.
func (a *approvals) pending(threadID string) (*parkedRun, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	run, ok := a.runs[threadID]
	return run, ok
}

// expiredID reports whether id is an interrupt of threadID dropped by the TTL.
func (a *approvals) expiredID(threadID, id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.expired[threadID]
	return ok && e.id == id
}

// take removes run from the registry, if it is still parked: the caller then
// owns it.
func (a *approvals) take(run *parkedRun) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.runs[run.threadID] != run {
		return false
	}
	delete(a.runs, run.threadID)
	return true
}

// janitor cancels the runs whose interrupt expired, until ctx ends.
func (a *approvals) janitor(ctx context.Context) {
	ticker := time.NewTicker(approvalJanitorInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			a.evictExpired(now)
		}
	}
}

func (a *approvals) evictExpired(now time.Time) {
	var evicted []*parkedRun
	a.mu.Lock()
	for threadID, e := range a.expired {
		if now.After(e.until) {
			delete(a.expired, threadID)
		}
	}
	for threadID, run := range a.runs {
		if now.After(run.expiresAt) {
			delete(a.runs, threadID)
			a.expired[threadID] = expiredInterrupt{id: run.interruptID, until: now.Add(a.ttl)}
			evicted = append(evicted, run)
		}
	}
	a.mu.Unlock()
	// The thread stays busy until its run has stored the canceled call.
	for _, run := range evicted {
		run.cancelAndDrain()
	}
}

// shutdown cancels the parked runs; parking fails from now on. Each run frees
// its shutdown slot once drained, which the server waits for.
func (a *approvals) shutdown() {
	a.mu.Lock()
	a.closed = true
	runs := a.runs
	a.runs = make(map[string]*parkedRun)
	a.mu.Unlock()
	for _, run := range runs {
		go run.cancelAndDrain()
	}
}

// resumeError is a resume the server refuses, with its HTTP status.
type resumeError struct {
	status  int
	message string
}

func (e *resumeError) Error() string { return e.message }

// checkResume validates the resume entries of a request against the run
// parked on its thread. It changes nothing.
func checkResume(run *parkedRun, entries []resumeEntry) error {
	var unknown []string
	answered := false
	for _, e := range entries {
		if e.interruptID != run.interruptID {
			unknown = append(unknown, e.interruptID)
			continue
		}
		answered = true
		if e.cancelled {
			continue
		}
		if allowed := toolapproval.AllowedDecisions(run.grant); !slices.Contains(allowed, e.decision) {
			return badResume(fmt.Sprintf("resume: decision %q not allowed for interrupt %s; expected [%s]", e.decision, run.interruptID, strings.Join(allowed, ", ")))
		}
		if e.grant != nil && *e.grant != run.grant {
			return badResume(fmt.Sprintf("resume: grant %q does not match the grant of interrupt %s", *e.grant, run.interruptID))
		}
	}
	if len(unknown) > 0 {
		return badResume(fmt.Sprintf("resume: unknown interruptId %q for this threadId", unknown[0]))
	}
	if !answered {
		return badResume(fmt.Sprintf("resume: interrupt %s is not addressed", run.interruptID))
	}
	return nil
}

func badResume(message string) error {
	return &resumeError{status: http.StatusBadRequest, message: message}
}

// resumeRequest maps the entry resolving run to the runtime decision.
func resumeRequest(run *parkedRun, entries []resumeEntry) runtime.ResumeRequest {
	for _, e := range entries {
		if e.interruptID != run.interruptID {
			continue
		}
		if e.cancelled {
			return runtime.ResumeReject("the user cancelled the approval request")
		}
		return toolapproval.ResumeRequest(e.decision, e.reason, run.grant)
	}
	return runtime.ResumeReject("")
}
