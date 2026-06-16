package proxmox

import (
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/grafana/alloy/internal/component/common/config"
	"github.com/grafana/alloy/syntax/alloytypes"
)

// Roles supported by the component. A guest role discovers QEMU virtual
// machines and LXC containers, while a node role discovers the cluster nodes.
const (
	roleGuest = "guest"
	roleNode  = "node"
)

// Guest types reported by the Proxmox API and accepted by the optional type
// pre-filter.
const (
	typeQEMU = "qemu"
	typeLXC  = "lxc"
	typeNode = "node"
)

// validStatuses is the set of statuses accepted by the optional status
// pre-filter. Guests report running, stopped, or paused; nodes report online or
// offline.
var validStatuses = []string{"running", "stopped", "paused", "online", "offline"}

// Arguments configures the discovery.proxmox component.
type Arguments struct {
	Host     string            `alloy:"host,attr"`
	Port     int               `alloy:"port,attr,optional"`
	APIToken alloytypes.Secret `alloy:"api_token,attr"`

	RefreshInterval time.Duration `alloy:"refresh_interval,attr,optional"`
	Role            string        `alloy:"role,attr,optional"`
	ResolveIP       bool          `alloy:"resolve_ip,attr,optional"`

	// Optional pre-filters. These are a scoping convenience applied to the
	// discovered inventory; the primary selection of targets is expected to
	// happen downstream with discovery.relabel.
	Node   []string `alloy:"node,attr,optional"`
	Type   string   `alloy:"type,attr,optional"`
	Status string   `alloy:"status,attr,optional"`

	TLSConfig config.TLSConfig `alloy:"tls_config,block,optional"`
}

// DefaultArguments holds the default settings for the discovery.proxmox
// component.
var DefaultArguments = Arguments{
	Port:            8006,
	RefreshInterval: 60 * time.Second,
	Role:            roleGuest,
	ResolveIP:       false,
}

// SetToDefault implements syntax.Defaulter.
func (args *Arguments) SetToDefault() {
	*args = DefaultArguments
}

// Validate implements syntax.Validator.
func (args *Arguments) Validate() error {
	if args.Host == "" {
		return fmt.Errorf("host must be configured")
	}
	if len(args.APIToken) == 0 {
		return fmt.Errorf("api_token must be configured")
	}
	if args.Role != roleGuest && args.Role != roleNode {
		return fmt.Errorf("role must be one of %q or %q, got %q", roleGuest, roleNode, args.Role)
	}
	if args.Type != "" && args.Type != typeQEMU && args.Type != typeLXC {
		return fmt.Errorf("type must be one of %q or %q, got %q", typeQEMU, typeLXC, args.Type)
	}
	if args.Status != "" && !slices.Contains(validStatuses, args.Status) {
		return fmt.Errorf("status must be one of %v, got %q", validStatuses, args.Status)
	}
	if args.RefreshInterval <= 0 {
		return fmt.Errorf("refresh_interval must be greater than 0")
	}
	if _, err := args.baseURL(); err != nil {
		return err
	}
	return args.TLSConfig.Validate()
}

// baseURL builds the Proxmox API base URL (including the /api2/json prefix) from
// the configured host and port. The host may be a bare hostname, a host:port
// pair, or a full URL; https and the configured port are added when missing.
func (args *Arguments) baseURL() (string, error) {
	host := args.Host
	if !strings.Contains(host, "://") {
		host = "https://" + host
	}

	u, err := url.Parse(host)
	if err != nil {
		return "", fmt.Errorf("invalid host %q: %w", args.Host, err)
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("invalid host %q: missing hostname", args.Host)
	}
	if u.Port() == "" && args.Port != 0 {
		u.Host = net.JoinHostPort(u.Hostname(), strconv.Itoa(args.Port))
	}
	// Drop any userinfo so credentials embedded in the host can't be sent on the
	// wire or end up in an error string. Authentication is the API token only.
	u.User = nil
	u.Path = "/api2/json"
	return u.String(), nil
}
