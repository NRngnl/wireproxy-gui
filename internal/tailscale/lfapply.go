package tailscale

import (
	"context"
	"slices"
	"strings"

	"github.com/NRngnl/wireproxy-gui/internal/localforward"
	"github.com/NRngnl/wireproxy-gui/internal/profile"
	"github.com/NRngnl/wireproxy-gui/internal/socksconn"
)

func (p *process) startLocalForwards(ctx context.Context, node tsNode, timeouts socksconn.Timeouts, rules []profile.LocalForward, changed func()) {
	dialer := localforward.Dialer{TCP: noNetstack, UDP: noNetstack}
	client, err := node.LocalClient()
	if err == nil {
		peers := newPeerView(ctx, node, client, changed)
		dialer = localForwardDialer(node, peers)
		p.mu.Lock()
		p.peers = peers
		p.mu.Unlock()
	}
	set := localforward.New(ctx, dialer, timeouts, changed)
	p.mu.Lock()
	closed := p.closed
	if !closed {
		p.localForwards = set
	}
	p.mu.Unlock()
	if closed {
		set.Close()
		return
	}
	set.Apply(rules)
}

func (r *Runner) localForwardRefs(profileID string) (*localforward.Set, *peerView) {
	proc := r.process(strings.TrimSpace(profileID))
	if proc == nil {
		return nil, nil
	}
	proc.mu.Lock()
	defer proc.mu.Unlock()
	return proc.localForwards, proc.peers
}

// ApplyLocalForwards reconciles the running profile's local forwards with next, which must be normalized and validated.
func (r *Runner) ApplyLocalForwards(_ context.Context, profileID string, next []profile.LocalForward) error {
	set, _ := r.localForwardRefs(profileID)
	if set == nil {
		return ErrNotRunning
	}
	set.Apply(next)
	return nil
}

// RetryLocalForward rebinds a local forward that is in the error state.
func (r *Runner) RetryLocalForward(profileID string, key profile.LocalForwardKey) {
	if set, _ := r.localForwardRefs(profileID); set != nil {
		set.Retry(key)
	}
}

// LocalForwardStates returns the live state of each local forward of a running profile.
func (r *Runner) LocalForwardStates(profileID string) []localforward.State {
	set, peers := r.localForwardRefs(profileID)
	if set == nil {
		return nil
	}
	states := set.States()
	if peers == nil {
		return states
	}
	peers.kick()
	idx := peers.index.Load()
	if idx == nil {
		return states
	}
	for i := range states {
		states[i].Path = idx.path(states[i].Target)
	}
	return states
}

// LocalForwardTargets lists the DNS names of the tailnet peers of a running profile.
func (r *Runner) LocalForwardTargets(profileID string) []string {
	_, peers := r.localForwardRefs(profileID)
	if peers == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(peers.ctx, r.timeouts.Dial)
	defer cancel()
	idx, err := peers.get(ctx)
	if err != nil {
		return nil
	}
	return slices.Clone(idx.names)
}
