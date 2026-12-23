package netem

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/prometheus/client_golang/prometheus"

	"quixiot/internal/impair"
)

// ProfileOptions names what ApplyProfile shapes and where it reports.
type ProfileOptions struct {
	Profile   string    // a builtin impair profile name
	Subnet    string    // CIDR of the interface to shape
	Scale     int       // devices sharing the interface
	Direction Direction // the direction this host's egress carries
	Transport string    // quic, h2 or h1, for the metric labels
	Registry  prometheus.Registerer
	Logger    *slog.Logger
}

// ApplyProfile shapes the interface in o.Subnet with the named proxy
// profile and registers its counters. It returns a function that removes
// the qdisc.
func ApplyProfile(ctx context.Context, o ProfileOptions) (func(), error) {
	p, ok := impair.BuiltinProfile(o.Profile)
	if !ok {
		return nil, fmt.Errorf("netem: unknown profile %q", o.Profile)
	}
	if o.Subnet == "" {
		return nil, errors.New("netem: a subnet is required to pick the interface")
	}
	rule, err := FromProfile(p, o.Direction, o.Scale)
	if err != nil {
		return nil, err
	}
	dev, err := InterfaceIn(o.Subnet)
	if err != nil {
		return nil, err
	}
	undo, err := Apply(ctx, dev, rule)
	if err != nil {
		return nil, err
	}
	if o.Registry != nil {
		if err := o.Registry.Register(NewCollector(dev, o.Transport, o.Profile, rule)); err != nil {
			undo()
			return nil, err
		}
	}
	if o.Logger != nil {
		o.Logger.Info("netem applied", "dev", dev, "profile", o.Profile, "direction", o.Direction,
			"tc", ReplaceCommand(dev, rule))
	}
	return undo, nil
}
