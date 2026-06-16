// Package proxmox implements the discovery.proxmox community component, which
// discovers Proxmox VE virtual machines, LXC containers, and nodes and exposes
// them as scrape targets.
//
// Maintainers:
//   - @Richardds
package proxmox

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/go-kit/log"

	"github.com/grafana/alloy/internal/component"
	"github.com/grafana/alloy/internal/component/discovery"
	"github.com/grafana/alloy/internal/runtime/logging/level"
	"github.com/grafana/alloy/internal/service/livedebugging"
)

func init() {
	component.Register(component.Registration{
		Name:      "discovery.proxmox",
		Community: true,
		Args:      Arguments{},
		Exports:   discovery.Exports{},

		Build: func(opts component.Options, args component.Arguments) (component.Component, error) {
			return New(opts, args.(Arguments))
		},
	})
}

// Component implements the discovery.proxmox component.
type Component struct {
	opts          component.Options
	logger        log.Logger
	onStateChange func(e component.Exports)

	mut    sync.RWMutex
	args   Arguments
	client *client

	argsUpdates chan Arguments

	debugDataPublisher livedebugging.DebugDataPublisher
}

var (
	_ component.Component     = (*Component)(nil)
	_ component.LiveDebugging = (*Component)(nil)
)

// New creates a new discovery.proxmox component.
func New(opts component.Options, args Arguments) (*Component, error) {
	debugDataPublisher, err := opts.GetServiceData(livedebugging.ServiceName)
	if err != nil {
		return nil, err
	}

	cli, err := newClient(args)
	if err != nil {
		return nil, err
	}

	c := &Component{
		opts:               opts,
		logger:             opts.Logger,
		onStateChange:      opts.OnStateChange,
		args:               args,
		client:             cli,
		argsUpdates:        make(chan Arguments),
		debugDataPublisher: debugDataPublisher.(livedebugging.DebugDataPublisher),
	}

	return c, nil
}

// Run implements component.Component. It polls the Proxmox API on a ticker,
// refreshing immediately on start and whenever the configuration is updated. A
// failed refresh is logged and the previously published targets are retained, so
// a transient API error never tears the component down.
func (c *Component) Run(ctx context.Context) error {
	c.mut.RLock()
	interval := c.args.RefreshInterval
	c.mut.RUnlock()

	c.refresh(ctx)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			c.refresh(ctx)
		case newArgs := <-c.argsUpdates:
			cli, err := newClient(newArgs)
			if err != nil {
				// Update already validates the arguments, so this should not
				// happen; log defensively and keep the previous client.
				level.Error(c.logger).Log("msg", "failed to build Proxmox client from updated arguments", "err", err)
				continue
			}

			c.mut.Lock()
			c.args = newArgs
			c.client = cli
			interval = newArgs.RefreshInterval
			c.mut.Unlock()

			c.refresh(ctx)
			ticker.Reset(interval)
		}
	}
}

// refresh performs a single discovery pass and publishes the resulting targets.
func (c *Component) refresh(ctx context.Context) {
	targets, err := c.discover(ctx)
	if err != nil {
		level.Error(c.logger).Log("msg", "failed to refresh Proxmox targets", "err", err)
		return
	}

	c.publish(targets)
}

// publish exports the targets and forwards them to the live-debugging stream.
func (c *Component) publish(targets []discovery.Target) {
	c.onStateChange(discovery.Exports{Targets: targets})

	componentID := livedebugging.ComponentID(c.opts.ID)
	c.debugDataPublisher.PublishIfActive(livedebugging.NewData(
		componentID,
		livedebugging.Target,
		uint64(len(targets)),
		func() string { return fmt.Sprintf("%s", targets) },
	))
}

// Update implements component.Component.
func (c *Component) Update(args component.Arguments) error {
	c.argsUpdates <- args.(Arguments)
	return nil
}

// LiveDebugging implements component.LiveDebugging.
func (c *Component) LiveDebugging() {}
