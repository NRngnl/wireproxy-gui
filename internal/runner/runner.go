package runner

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/NRngnl/wireproxy-gui/internal/connection"
	"github.com/NRngnl/wireproxy-gui/internal/profile"
)

// Backend is the runtime-adapter contract used by the dispatcher.
type Backend interface {
	Events() <-chan connection.Event
	ForwardChanges() *connection.Signal
	Running(profileID string) bool
	ExitNodes(context.Context, string) ([]connection.ExitNode, error)
	UpdateExitNode(context.Context, string, profile.TailscaleConfig) error
	Logout(context.Context, string) error
	ApplyLocalForwards(context.Context, string, []profile.LocalForward) error
	RetryLocalForward(profileID string, key profile.LocalForwardKey)
	LocalForwardStates(profileID string) []connection.LocalForwardState
	LocalForwardTargets(profileID string) []string
	Start(context.Context, profile.Profile) error
	Stop(profileID string) bool
	StopAll()
	StopAllAndWait(context.Context) error
}

type Runner struct {
	events         chan connection.Event
	forwardChanges *connection.Signal

	wireguard Backend
	tailscale Backend

	mu      sync.Mutex
	backing map[string]profile.BackendKind
}

func New(wireguard, tailscale Backend) *Runner {
	r := &Runner{
		events:         make(chan connection.Event, 512),
		forwardChanges: connection.NewSignal(),
		wireguard:      wireguard,
		tailscale:      tailscale,
		backing:        map[string]profile.BackendKind{},
	}
	r.forward(profile.BackendWireGuard, wireguard)
	r.forward(profile.BackendTailscale, tailscale)
	return r
}

func (r *Runner) Events() <-chan connection.Event {
	return r.events
}

// ForwardChanges reports profiles whose local forward state changed on either backend.
func (r *Runner) ForwardChanges() *connection.Signal {
	return r.forwardChanges
}

func (r *Runner) Running(profileID string) bool {
	return r.wireguard.Running(profileID) || r.tailscale.Running(profileID)
}

func (r *Runner) ExitNodes(ctx context.Context, profileID string) ([]connection.ExitNode, error) {
	if backend, ok := r.runningBackend(profileID); ok {
		return backend.ExitNodes(ctx, profileID)
	}
	return nil, connection.ErrExitNodesUnavailable
}

func (r *Runner) UpdateExitNode(ctx context.Context, profileID string, cfg profile.TailscaleConfig) error {
	if backend, ok := r.runningBackend(profileID); ok {
		return backend.UpdateExitNode(ctx, profileID, cfg)
	}
	return connection.ErrExitNodesUnavailable
}

func (r *Runner) Logout(ctx context.Context, profileID string) error {
	if backend, ok := r.activeBackend(profileID); ok {
		return backend.Logout(ctx, profileID)
	}
	return r.tailscale.Logout(ctx, profileID)
}

func (r *Runner) Start(ctx context.Context, p profile.Profile) error {
	p.Normalize()
	backend, kind, err := r.backendFor(p)
	if err != nil {
		return err
	}
	r.mu.Lock()
	if _, ok := r.backing[p.ID]; ok {
		r.mu.Unlock()
		return fmt.Errorf("%s: %w", p.Name, connection.ErrAlreadyConnected)
	}
	r.backing[p.ID] = kind
	r.mu.Unlock()

	err = backend.Start(ctx, p)
	if err != nil {
		r.removeBacking(p.ID, kind)
		return err
	}
	return nil
}

func (r *Runner) ApplyLocalForwards(ctx context.Context, profileID string, next []profile.LocalForward) error {
	return r.owner(profileID).ApplyLocalForwards(ctx, profileID, next)
}

func (r *Runner) RetryLocalForward(profileID string, key profile.LocalForwardKey) {
	r.owner(profileID).RetryLocalForward(profileID, key)
}

func (r *Runner) LocalForwardStates(profileID string) []connection.LocalForwardState {
	return r.owner(profileID).LocalForwardStates(profileID)
}

func (r *Runner) LocalForwardTargets(profileID string) []string {
	return r.owner(profileID).LocalForwardTargets(profileID)
}

func (r *Runner) owner(profileID string) Backend {
	if backend, ok := r.runningBackend(profileID); ok {
		return backend
	}
	return r.wireguard
}

func (r *Runner) activeBackend(profileID string) (Backend, bool) {
	r.mu.Lock()
	kind, ok := r.backing[profileID]
	r.mu.Unlock()
	if !ok {
		return nil, false
	}
	return r.backendByKind(kind), true
}

func (r *Runner) runningBackend(profileID string) (Backend, bool) {
	if backend, ok := r.activeBackend(profileID); ok {
		return backend, true
	}
	if r.tailscale.Running(profileID) {
		return r.tailscale, true
	}
	return nil, false
}

func (r *Runner) Stop(profileID string) bool {
	if backend, ok := r.activeBackend(profileID); ok && backend.Stop(profileID) {
		return true
	}
	return r.wireguard.Stop(profileID) || r.tailscale.Stop(profileID)
}

func (r *Runner) StopAll() {
	r.wireguard.StopAll()
	r.tailscale.StopAll()
}

func (r *Runner) StopAllAndWait(ctx context.Context) error {
	return errors.Join(
		r.wireguard.StopAllAndWait(ctx),
		r.tailscale.StopAllAndWait(ctx),
	)
}

func (r *Runner) backendFor(p profile.Profile) (Backend, profile.BackendKind, error) {
	switch {
	case p.IsWireGuard():
		return r.wireguard, profile.BackendWireGuard, nil
	case p.IsTailscale():
		return r.tailscale, profile.BackendTailscale, nil
	default:
		return nil, "", profile.ErrBackendKindInvalid
	}
}

func (r *Runner) backendByKind(kind profile.BackendKind) Backend {
	if kind == profile.BackendTailscale {
		return r.tailscale
	}
	return r.wireguard
}

func (r *Runner) removeBacking(profileID string, kind profile.BackendKind) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.backing[profileID] == kind {
		delete(r.backing, profileID)
	}
}

func (r *Runner) forward(kind profile.BackendKind, source Backend) {
	source.ForwardChanges().Forward(r.forwardChanges)
	go func() {
		for event := range source.Events() {
			if event.Type == connection.EventStopped || event.Type == connection.EventError {
				r.removeBacking(event.ProfileID, kind)
			}
			select {
			case r.events <- event:
			default:
			}
		}
	}()
}
