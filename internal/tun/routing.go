package tun

import (
	"fmt"
	"io"
	"log/slog"
)

// Role selects how the host's routing and NAT are configured for a gateway
// deployment. It mirrors the pep role but is kept independent so internal/tun
// has no dependency on internal/pep.
type Role int

const (
	// RolePeer is the default point-to-point deployment: no host routing or NAT
	// changes are made (ConfigureHostNetwork is a no-op).
	RolePeer Role = iota
	// RoleClient routes all host traffic into the tunnel via a split default
	// route toward the peer gateway.
	RoleClient
	// RoleGateway enables IP forwarding and source NAT so the client's traffic
	// egresses to the internet through this host.
	RoleGateway
)

// HostNetParams carries what the platform routing/NAT setup needs. The daemon
// already runs with the privileges required to create the TUN, so applying
// these changes needs no additional privilege.
type HostNetParams struct {
	TunName  string
	LocalIP  string
	PeerIP   string
	WANIface string // gateway only; empty means auto-detect from the default route
	Logger   *slog.Logger
}

// hostCmd is one external command used to change or revert host networking.
type hostCmd struct {
	name string
	args []string
}

func (c hostCmd) run() error { return runCmd(c.name, c.args...) }

// step is a single reversible host-networking change: apply installs it and
// undo reverts it. A step with an empty undo command is not reverted.
type step struct {
	apply hostCmd
	undo  hostCmd
	desc  string
}

// ConfigureHostNetwork applies the role-specific host routing and NAT, and
// returns a cleanup function that reverts every change it made (in reverse
// order). For RolePeer it does nothing and returns a no-op cleanup.
//
// Setup is transactional: if any step fails, the steps already applied are
// reverted before returning the error, so the host is never left in a
// half-configured state.
func ConfigureHostNetwork(role Role, p HostNetParams) (func(), error) {
	log := p.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if role == RolePeer {
		return func() {}, nil
	}
	steps, err := buildRoutingSteps(role, p)
	if err != nil {
		return nil, err
	}
	applied := make([]step, 0, len(steps))
	for _, s := range steps {
		log.Info("host-net: applying", "step", s.desc)
		if err := s.apply.run(); err != nil {
			revertSteps(applied, log)
			return nil, fmt.Errorf("tun: host network setup failed at %q: %w", s.desc, err)
		}
		applied = append(applied, s)
	}
	return func() { revertSteps(applied, log) }, nil
}

// revertSteps undoes applied steps in reverse order, logging (but not aborting
// on) any failure so cleanup is best-effort and always attempts every step.
func revertSteps(applied []step, log *slog.Logger) {
	for i := len(applied) - 1; i >= 0; i-- {
		s := applied[i]
		if s.undo.name == "" {
			continue
		}
		log.Info("host-net: reverting", "step", s.desc)
		if err := s.undo.run(); err != nil {
			log.Warn("host-net: revert failed", "step", s.desc, "err", err)
		}
	}
}
