package proxmox

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	promconfig "github.com/prometheus/common/config"
)

// requestTimeout bounds a single HTTP request to the Proxmox API. The Proxmox
// guest-agent endpoints used for IP resolution can block when a guest is slow to
// respond, so each request is given an independent deadline.
const requestTimeout = 30 * time.Second

// maxResponseBytes caps how much of a Proxmox API response is read into memory,
// guarding against an unexpectedly large or malicious response body.
const maxResponseBytes = 64 << 20 // 64 MiB

// client talks to the Proxmox VE API using API-token authentication.
type client struct {
	httpClient *http.Client
	baseURL    string
	token      string
}

// newClient builds a client from the component arguments. It returns an error if
// the host or TLS settings can't be turned into a usable HTTP client.
func newClient(args Arguments) (*client, error) {
	baseURL, err := args.baseURL()
	if err != nil {
		return nil, err
	}

	tlsConfig, err := promconfig.NewTLSConfig(args.TLSConfig.Convert())
	if err != nil {
		return nil, fmt.Errorf("failed to build TLS config: %w", err)
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = tlsConfig

	return &client{
		httpClient: &http.Client{
			Transport: transport,
			// Don't follow redirects. The Proxmox API never redirects these
			// endpoints, and following one could resend the API token to a
			// different scheme or host, for example an https-to-http downgrade,
			// leaking the credential. A redirect surfaces as a non-200 status.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		baseURL: baseURL,
		token:   string(args.APIToken),
	}, nil
}

// get performs an authenticated GET request against the given API path and
// decodes the JSON response into out. The path must already be escaped.
//
// Error messages intentionally reference only the request path, never the API
// token, so the secret can't leak through logs or wrapped errors.
func (c *client) get(ctx context.Context, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return fmt.Errorf("failed to build request for %s: %w", path, err)
	}
	// Proxmox API-token authentication. The token never requires CSRF and is
	// sent as-is in the Authorization header.
	req.Header.Set("Authorization", "PVEAPIToken="+c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("request to %s failed: %w", path, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("failed to read response from %s: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("request to %s returned unexpected status %d", path, resp.StatusCode)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("failed to decode response from %s: %w", path, err)
	}
	return nil
}

// resource is a single entry returned by /cluster/resources. The same struct is
// reused for guests (type qemu or lxc) and nodes (type node); fields that don't
// apply to a given kind are left at their zero value.
type resource struct {
	ID     string  `json:"id"`
	VMID   int     `json:"vmid"`
	Name   string  `json:"name"`
	Node   string  `json:"node"`
	Type   string  `json:"type"`
	Status string  `json:"status"`
	Pool   string  `json:"pool"`
	Tags   string  `json:"tags"`
	MaxMem int64   `json:"maxmem"`
	MaxCPU float64 `json:"maxcpu"`
	Uptime int64   `json:"uptime"`
}

// getResources fetches the cluster inventory for the given role in a single
// request. The guest role maps to the API's vm type and the node role to its
// node type.
func (c *client) getResources(ctx context.Context, role string) ([]resource, error) {
	resourceType := "vm"
	if role == roleNode {
		resourceType = "node"
	}

	var resp struct {
		Data []resource `json:"data"`
	}
	path := "/cluster/resources?type=" + url.QueryEscape(resourceType)
	if err := c.get(ctx, path, &resp); err != nil {
		return nil, err
	}
	return resp.Data, nil
}

// ipEntry is a single address reported in an interface's ip-addresses list.
type ipEntry struct {
	Address string `json:"ip-address"`
}

// guestInterface is a network interface as reported by the QEMU guest-agent and
// LXC interfaces endpoints. The two endpoints use slightly different shapes, but
// both expose an ip-addresses list; LXC additionally reports inet/inet6 in CIDR
// notation, which is used as a fallback.
type guestInterface struct {
	IPAddresses []ipEntry `json:"ip-addresses"`
	Inet        string    `json:"inet"`
	Inet6       string    `json:"inet6"`
}

// addresses returns every candidate IP string reported for the interface, in
// API order, including the CIDR-form inet/inet6 fields with their prefix
// stripped.
func (i guestInterface) addresses() []string {
	out := make([]string, 0, len(i.IPAddresses)+2)
	for _, addr := range i.IPAddresses {
		if addr.Address != "" {
			out = append(out, addr.Address)
		}
	}
	if ip := stripCIDR(i.Inet); ip != "" {
		out = append(out, ip)
	}
	if ip := stripCIDR(i.Inet6); ip != "" {
		out = append(out, ip)
	}
	return out
}

// resolveIP returns the first routable IPv4 and IPv6 addresses for a guest. It
// degrades gracefully: any error (for example a stopped guest agent) results in
// empty strings rather than a failure, so a single unreachable guest never fails
// the whole refresh. The caller is responsible for logging.
func (c *client) resolveIP(ctx context.Context, r resource) (ipv4, ipv6 string, err error) {
	var interfaces []guestInterface

	switch r.Type {
	case typeQEMU:
		var resp struct {
			Data struct {
				Result []guestInterface `json:"result"`
			} `json:"data"`
		}
		path := fmt.Sprintf("/nodes/%s/qemu/%d/agent/network-get-interfaces", url.PathEscape(r.Node), r.VMID)
		if err := c.get(ctx, path, &resp); err != nil {
			return "", "", err
		}
		interfaces = resp.Data.Result
	case typeLXC:
		var resp struct {
			Data []guestInterface `json:"data"`
		}
		path := fmt.Sprintf("/nodes/%s/lxc/%d/interfaces", url.PathEscape(r.Node), r.VMID)
		if err := c.get(ctx, path, &resp); err != nil {
			return "", "", err
		}
		interfaces = resp.Data
	default:
		return "", "", nil
	}

	ipv4, ipv6 = selectIPs(interfaces)
	return ipv4, ipv6, nil
}

// selectIPs picks the first routable IPv4 and IPv6 addresses across the given
// interfaces, in API order. Loopback, link-local, and unspecified addresses are
// skipped.
func selectIPs(interfaces []guestInterface) (ipv4, ipv6 string) {
	for _, iface := range interfaces {
		for _, candidate := range iface.addresses() {
			ip := net.ParseIP(candidate)
			if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
				continue
			}
			if ip.To4() != nil {
				if ipv4 == "" {
					ipv4 = candidate
				}
			} else if ipv6 == "" {
				ipv6 = candidate
			}
			if ipv4 != "" && ipv6 != "" {
				return ipv4, ipv6
			}
		}
	}
	return ipv4, ipv6
}

// stripCIDR returns the address portion of a CIDR string such as "10.0.0.5/24",
// or the input unchanged when it carries no prefix. An empty or bare prefix
// returns the empty string.
func stripCIDR(cidr string) string {
	if cidr == "" {
		return ""
	}
	if i := strings.IndexByte(cidr, '/'); i >= 0 {
		return cidr[:i]
	}
	return cidr
}
