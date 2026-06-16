package proxmox

import (
	"context"
	"slices"
	"strconv"
	"strings"

	commonlabels "github.com/prometheus/common/model"

	"github.com/grafana/alloy/internal/component/discovery"
	"github.com/grafana/alloy/internal/runtime/logging/level"
)

// Meta labels attached to every discovered target. They carry the Proxmox
// metadata used to select and address targets downstream with
// discovery.relabel.
const (
	labelVMID   = "__meta_proxmox_vmid"
	labelName   = "__meta_proxmox_name"
	labelNode   = "__meta_proxmox_node"
	labelType   = "__meta_proxmox_type"
	labelStatus = "__meta_proxmox_status"
	labelPool   = "__meta_proxmox_pool"
	labelTags   = "__meta_proxmox_tags"
	labelIPv4   = "__meta_proxmox_ipv4"
	labelIPv6   = "__meta_proxmox_ipv6"
	labelMaxMem = "__meta_proxmox_maxmem"
	labelMaxCPU = "__meta_proxmox_maxcpu"
	labelUptime = "__meta_proxmox_uptime"
)

// tagSeparator is the character Proxmox uses to join a guest's tags in the API
// response. The component re-emits tags both joined and surrounded by this
// separator so relabel rules can match a whole tag without colliding with
// substrings.
const tagSeparator = ";"

// discover fetches the cluster inventory for the configured role, applies the
// optional pre-filters, resolves guest IPs when requested, and returns the
// resulting targets.
func (c *Component) discover(ctx context.Context) ([]discovery.Target, error) {
	c.mut.RLock()
	args := c.args
	cli := c.client
	c.mut.RUnlock()

	resources, err := cli.getResources(ctx, args.Role)
	if err != nil {
		return nil, err
	}

	targets := make([]discovery.Target, 0, len(resources))
	for _, r := range resources {
		if !matchesFilters(r, args) {
			continue
		}

		labels := labelsForResource(r)

		if args.ResolveIP && args.Role == roleGuest {
			ipv4, ipv6, err := cli.resolveIP(ctx, r)
			if err != nil {
				level.Debug(c.logger).Log(
					"msg", "could not resolve guest IP address",
					"vmid", r.VMID, "name", r.Name, "node", r.Node, "err", err,
				)
			}
			labels[labelIPv4] = ipv4
			labels[labelIPv6] = ipv6
			if ipv4 != "" {
				labels[string(commonlabels.AddressLabel)] = ipv4
			}
		}

		targets = append(targets, discovery.NewTargetFromMap(labels))
	}

	return targets, nil
}

// matchesFilters reports whether a resource passes the optional type, status,
// and node pre-filters. Empty filters match everything.
func matchesFilters(r resource, args Arguments) bool {
	if args.Type != "" && r.Type != args.Type {
		return false
	}
	if args.Status != "" && r.Status != args.Status {
		return false
	}
	if len(args.Node) > 0 && !slices.Contains(args.Node, r.Node) {
		return false
	}
	return true
}

// labelsForResource builds the base label set for a resource. The address
// defaults to the resource name; callers may override it with a resolved IP. IP
// labels are added by the caller only when IP resolution is enabled.
func labelsForResource(r resource) map[string]string {
	name := r.Name
	if name == "" {
		// Nodes report their identity in the node field rather than name.
		name = r.Node
	}

	labels := map[string]string{
		string(commonlabels.AddressLabel): name,
		labelName:                         name,
		labelNode:                         r.Node,
		labelType:                         r.Type,
		labelStatus:                       r.Status,
		labelMaxMem:                       strconv.FormatInt(r.MaxMem, 10),
		labelMaxCPU:                       strconv.FormatFloat(r.MaxCPU, 'f', -1, 64),
		labelUptime:                       strconv.FormatInt(r.Uptime, 10),
	}

	if r.Type != typeNode {
		labels[labelVMID] = strconv.Itoa(r.VMID)
		labels[labelTags] = formatTags(r.Tags)
	}
	if r.Pool != "" {
		labels[labelPool] = r.Pool
	}

	return labels
}

// formatTags re-emits a Proxmox tag string both joined and surrounded by the tag
// separator, for example ";mysql;prod;". This lets a relabel rule match a whole
// tag with a regex like ".*;mysql;.*" without matching substrings such as
// "mysql-old". An empty tag string yields an empty value.
func formatTags(tags string) string {
	parts := make([]string, 0)
	for _, tag := range strings.Split(tags, tagSeparator) {
		if tag = strings.TrimSpace(tag); tag != "" {
			parts = append(parts, tag)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return tagSeparator + strings.Join(parts, tagSeparator) + tagSeparator
}
