package ui

import (
	"context"
	"slices"

	"github.com/NRngnl/wireproxy-gui/internal/connection"
	"github.com/NRngnl/wireproxy-gui/internal/profile"
)

func (w *workbench) login() {
	id := w.draft.ID
	w.persistAndRun("Login to Tailscale", func() error { return w.core.Login(id) })
}

func (w *workbench) logout() {
	id := w.draft.ID
	go func() {
		err := w.core.Logout(context.Background(), id)
		w.report("Logout from Tailscale", err)
		w.selectProfile(id)
	}()
}

func (w *workbench) refreshExitNodes() {
	if w.exitBusy {
		return
	}
	w.exitBusy = true
	w.exitSeq++
	id, seq := w.draft.ID, w.exitSeq
	go func() {
		nodes, err := w.core.ExitNodes(context.Background(), id)
		w.window.Update(func() { w.applyExitNodes(id, seq, nodes, err) })
	}()
}

func (w *workbench) applyExitNodes(id string, seq int, nodes []connection.ExitNode, err error) {
	if w.draft.ID != id || w.exitSeq != seq {
		return
	}
	w.exitBusy = false
	if err != nil {
		w.setNotice("Refresh exit nodes", err)
		return
	}
	w.exitNodes = nodes
}

func (w *workbench) addForward() {
	port, ok := parsePort(w.fwdPort)
	var err error
	if !ok {
		err = profile.ErrPortForwardPortOutOfRange
	}
	next := append(slices.Clone(w.draft.Forwards), profile.PortForward{ListenPort: port, Protocol: forwardProtocol(w.fwdProto), TargetAddr: w.fwdTarget})
	if err == nil {
		cfg := profile.TailscaleConfig{PortForwards: next}
		cfg.Normalize()
		err = cfg.Validate()
		next = cfg.PortForwards
	}
	if err != nil {
		w.report("Add port forward", err)
		return
	}
	w.draft.Forwards, w.fwdPort, w.fwdTarget = next, "", ""
}
