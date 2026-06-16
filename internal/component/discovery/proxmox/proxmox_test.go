package proxmox

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"

	"github.com/grafana/alloy/internal/component"
	"github.com/grafana/alloy/internal/component/discovery"
	"github.com/grafana/alloy/internal/runtime/componenttest"
	"github.com/grafana/alloy/syntax"
	"github.com/grafana/alloy/syntax/alloytypes"
)

// testToken is a recognizable, fake API token used to assert the Authorization
// header and that the secret never leaks into logs or errors.
const testToken = "alloy@pve!discovery=00000000-1111-2222-3333-444444444444"

// testSecret is the secret portion of testToken; it must never appear in logs,
// errors, or target output.
const testSecret = "00000000-1111-2222-3333-444444444444"

const guestResourcesFixture = `{"data":[
  {"id":"qemu/100","vmid":100,"name":"mysql-prod","node":"pve","type":"qemu","status":"running","tags":"mysql;prod","pool":"databases","maxmem":4294967296,"maxcpu":2,"uptime":56759},
  {"id":"qemu/101","vmid":101,"name":"legacy-db","node":"pve","type":"qemu","status":"stopped","tags":"mysql-old","maxmem":2147483648,"maxcpu":1,"uptime":0},
  {"id":"lxc/200","vmid":200,"name":"web-01","node":"pve2","type":"lxc","status":"running","tags":"web;prod","maxmem":1073741824,"maxcpu":2,"uptime":152569},
  {"id":"lxc/201","vmid":201,"name":"cache-01","node":"pve2","type":"lxc","status":"running","tags":"","maxmem":536870912,"maxcpu":1,"uptime":100}
]}`

const nodeResourcesFixture = `{"data":[
  {"id":"node/pve","node":"pve","type":"node","status":"online","maxmem":98684526592,"maxcpu":32,"uptime":1220156},
  {"id":"node/pve2","node":"pve2","type":"node","status":"online","maxmem":98684526592,"maxcpu":32,"uptime":500000}
]}`

// qemuInterfacesFixture mirrors the QEMU guest-agent response, including the
// loopback and a docker bridge that must be skipped in favor of the first
// routable address.
const qemuInterfacesFixture = `{"data":{"result":[
  {"name":"lo","ip-addresses":[{"ip-address":"127.0.0.1","ip-address-type":"ipv4"},{"ip-address":"::1","ip-address-type":"ipv6"}]},
  {"name":"eth0","ip-addresses":[{"ip-address":"10.0.0.10","ip-address-type":"ipv4"},{"ip-address":"fe80::1","ip-address-type":"ipv6"},{"ip-address":"2001:db8::10","ip-address-type":"ipv6"}]},
  {"name":"docker0","ip-addresses":[{"ip-address":"172.30.0.1","ip-address-type":"ipv4"}]}
]}}`

// lxcInterfacesFixture mirrors the LXC interfaces response, which uses inet/inet6
// CIDR fields and ip-address-type values of inet/inet6.
const lxcInterfacesFixture = `{"data":[
  {"name":"lo","inet":"127.0.0.1/8","inet6":"::1/128","ip-addresses":[{"ip-address":"127.0.0.1","ip-address-type":"inet"},{"ip-address":"::1","ip-address-type":"inet6"}]},
  {"name":"eth0","inet":"10.0.0.20/24","inet6":"2001:db8::20/64","ip-addresses":[{"ip-address":"10.0.0.20","ip-address-type":"inet"},{"ip-address":"fe80::20","ip-address-type":"inet6"},{"ip-address":"2001:db8::20","ip-address-type":"inet6"}]}
]}`

// lxcLoopbackOnlyFixture exercises graceful degradation: a guest with no
// routable address resolves to empty IPs without failing the refresh.
const lxcLoopbackOnlyFixture = `{"data":[
  {"name":"lo","ip-addresses":[{"ip-address":"127.0.0.1","ip-address-type":"inet"}]}
]}`

// mockServer is an httptest-backed Proxmox API used by the component tests.
type mockServer struct {
	*httptest.Server

	mut      sync.Mutex
	lastAuth string
}

func (m *mockServer) authHeader() string {
	m.mut.Lock()
	defer m.mut.Unlock()
	return m.lastAuth
}

func newMockServer(t *testing.T) *mockServer {
	t.Helper()

	ms := &mockServer{}
	mux := http.NewServeMux()

	record := func(r *http.Request) {
		ms.mut.Lock()
		ms.lastAuth = r.Header.Get("Authorization")
		ms.mut.Unlock()
	}

	mux.HandleFunc("/api2/json/cluster/resources", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		switch r.URL.Query().Get("type") {
		case "vm":
			_, _ = w.Write([]byte(guestResourcesFixture))
		case "node":
			_, _ = w.Write([]byte(nodeResourcesFixture))
		default:
			http.Error(w, "missing type", http.StatusBadRequest)
		}
	})

	mux.HandleFunc("/api2/json/nodes/{node}/qemu/{vmid}/agent/network-get-interfaces", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		switch r.PathValue("vmid") {
		case "100":
			_, _ = w.Write([]byte(qemuInterfacesFixture))
		default:
			// Simulates a guest with a stopped or missing guest agent.
			http.Error(w, `{"data":null}`, http.StatusInternalServerError)
		}
	})

	mux.HandleFunc("/api2/json/nodes/{node}/lxc/{vmid}/interfaces", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		switch r.PathValue("vmid") {
		case "200":
			_, _ = w.Write([]byte(lxcInterfacesFixture))
		default:
			_, _ = w.Write([]byte(lxcLoopbackOnlyFixture))
		}
	})

	ms.Server = httptest.NewServer(mux)
	t.Cleanup(ms.Close)
	return ms
}

// defaultArgs returns valid arguments pointed at the mock server.
func defaultArgs(host string) Arguments {
	args := DefaultArguments
	args.Host = host
	args.APIToken = alloytypes.Secret(testToken)
	return args
}

// runAndWait runs the component to its first export and returns the discovered
// targets keyed by their name label.
func runAndWait(t *testing.T, args Arguments) map[string]map[string]string {
	t.Helper()

	tc, err := componenttest.NewControllerFromID(nil, "discovery.proxmox")
	require.NoError(t, err)

	go func() {
		_ = tc.Run(componenttest.TestContext(t), args)
	}()

	require.NoError(t, tc.WaitExports(5*time.Second))
	return targetsByName(tc.Exports().(discovery.Exports).Targets)
}

func targetsByName(targets []discovery.Target) map[string]map[string]string {
	out := make(map[string]map[string]string, len(targets))
	for _, target := range targets {
		m := target.AsMap()
		out[m[labelName]] = m
	}
	return out
}

func TestSetToDefault(t *testing.T) {
	var args Arguments
	args.SetToDefault()

	require.Equal(t, 8006, args.Port)
	require.Equal(t, 60*time.Second, args.RefreshInterval)
	require.Equal(t, roleGuest, args.Role)
	require.False(t, args.ResolveIP)
}

func TestValidate(t *testing.T) {
	base := func() Arguments {
		a := DefaultArguments
		a.Host = "pve.example.com"
		a.APIToken = alloytypes.Secret(testToken)
		return a
	}

	tests := []struct {
		name      string
		mutate    func(a *Arguments)
		errSubstr string
	}{
		{name: "valid", mutate: func(*Arguments) {}},
		{name: "valid full url", mutate: func(a *Arguments) { a.Host = "https://pve.example.com:8006" }},
		{name: "empty host", mutate: func(a *Arguments) { a.Host = "" }, errSubstr: "host must be configured"},
		{name: "empty token", mutate: func(a *Arguments) { a.APIToken = "" }, errSubstr: "api_token must be configured"},
		{name: "bad role", mutate: func(a *Arguments) { a.Role = "cluster" }, errSubstr: "role must be one of"},
		{name: "bad type", mutate: func(a *Arguments) { a.Type = "container" }, errSubstr: "type must be one of"},
		{name: "valid type", mutate: func(a *Arguments) { a.Type = typeLXC }},
		{name: "bad status", mutate: func(a *Arguments) { a.Status = "frozen" }, errSubstr: "status must be one of"},
		{name: "valid status", mutate: func(a *Arguments) { a.Status = "running" }},
		{name: "zero refresh interval", mutate: func(a *Arguments) { a.RefreshInterval = 0 }, errSubstr: "refresh_interval must be greater than 0"},
		{name: "negative refresh interval", mutate: func(a *Arguments) { a.RefreshInterval = -1 }, errSubstr: "refresh_interval must be greater than 0"},
		{name: "missing hostname", mutate: func(a *Arguments) { a.Host = "https://" }, errSubstr: "missing hostname"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args := base()
			tc.mutate(&args)
			err := args.Validate()
			if tc.errSubstr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.errSubstr)
			}
		})
	}
}

func TestArgumentsUnmarshal(t *testing.T) {
	cfg := `
		host       = "pve.example.com"
		api_token  = "` + testToken + `"
		resolve_ip = true
		role       = "guest"
		type       = "qemu"
		status     = "running"
		node       = ["pve", "pve2"]

		tls_config {
			insecure_skip_verify = true
		}
	`

	var args Arguments
	require.NoError(t, syntax.Unmarshal([]byte(cfg), &args))
	require.Equal(t, "pve.example.com", args.Host)
	require.Equal(t, 8006, args.Port)
	require.True(t, args.ResolveIP)
	require.Equal(t, typeQEMU, args.Type)
	require.Equal(t, []string{"pve", "pve2"}, args.Node)
	require.True(t, args.TLSConfig.InsecureSkipVerify)
}

func TestArgumentsUnmarshalBad(t *testing.T) {
	cfg := `
		host      = "pve.example.com"
		api_token = "` + testToken + `"
		role      = "bogus"
	`
	var args Arguments
	require.ErrorContains(t, syntax.Unmarshal([]byte(cfg), &args), "role must be one of")
}

func TestFormatTags(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"mysql", ";mysql;"},
		{"mysql;prod", ";mysql;prod;"},
		{" mysql ; prod ", ";mysql;prod;"},
		{"mysql-old", ";mysql-old;"},
	}
	for _, tc := range tests {
		require.Equal(t, tc.want, formatTags(tc.in), "formatTags(%q)", tc.in)
	}
}

// TestTagKeepSemantics verifies that the surrounded tag value lets a relabel-style
// keep regex match a whole tag without matching a colliding substring.
func TestTagKeepSemantics(t *testing.T) {
	keep := regexp.MustCompile(".*;mysql;.*")
	require.True(t, keep.MatchString(formatTags("mysql;prod")))
	require.True(t, keep.MatchString(formatTags("prod;mysql")))
	require.False(t, keep.MatchString(formatTags("mysql-old")))
	require.False(t, keep.MatchString(formatTags("")))
}

func TestSelectIPs(t *testing.T) {
	tests := []struct {
		name   string
		ifaces []guestInterface
		wantV4 string
		wantV6 string
	}{
		{
			name: "prefers first routable ipv4 in order, skips loopback and link-local",
			ifaces: []guestInterface{
				{IPAddresses: addrs("127.0.0.1", "::1")},
				{IPAddresses: addrs("10.0.0.10", "fe80::1", "2001:db8::10")},
				{IPAddresses: addrs("172.30.0.1")},
			},
			wantV4: "10.0.0.10",
			wantV6: "2001:db8::10",
		},
		{
			name:   "cidr fallback from inet fields",
			ifaces: []guestInterface{{Inet: "10.0.0.20/24", Inet6: "2001:db8::20/64"}},
			wantV4: "10.0.0.20",
			wantV6: "2001:db8::20",
		},
		{
			name:   "only loopback yields empty",
			ifaces: []guestInterface{{IPAddresses: addrs("127.0.0.1", "::1")}},
			wantV4: "",
			wantV6: "",
		},
		{
			name:   "no interfaces yields empty",
			ifaces: nil,
			wantV4: "",
			wantV6: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v4, v6 := selectIPs(tc.ifaces)
			require.Equal(t, tc.wantV4, v4)
			require.Equal(t, tc.wantV6, v6)
		})
	}
}

func addrs(values ...string) []ipEntry {
	out := make([]ipEntry, len(values))
	for i, v := range values {
		out[i].Address = v
	}
	return out
}

func TestMatchesFilters(t *testing.T) {
	r := resource{Type: typeLXC, Status: "running", Node: "pve2"}

	require.True(t, matchesFilters(r, Arguments{}))
	require.True(t, matchesFilters(r, Arguments{Type: typeLXC}))
	require.False(t, matchesFilters(r, Arguments{Type: typeQEMU}))
	require.True(t, matchesFilters(r, Arguments{Status: "running"}))
	require.False(t, matchesFilters(r, Arguments{Status: "stopped"}))
	require.True(t, matchesFilters(r, Arguments{Node: []string{"pve", "pve2"}}))
	require.False(t, matchesFilters(r, Arguments{Node: []string{"pve"}}))
}

func TestBaseURL(t *testing.T) {
	tests := []struct {
		host string
		port int
		want string
	}{
		{"pve.example.com", 8006, "https://pve.example.com:8006/api2/json"},
		{"pve.example.com:9006", 8006, "https://pve.example.com:9006/api2/json"},
		{"https://pve.example.com:8006", 8006, "https://pve.example.com:8006/api2/json"},
		{"https://pve.example.com", 8006, "https://pve.example.com:8006/api2/json"},
		{"http://127.0.0.1:34567", 8006, "http://127.0.0.1:34567/api2/json"},
	}
	for _, tc := range tests {
		args := Arguments{Host: tc.host, Port: tc.port}
		got, err := args.baseURL()
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
}

func TestDiscoverGuestsResolveIP(t *testing.T) {
	ms := newMockServer(t)
	args := defaultArgs(ms.URL)
	args.ResolveIP = true

	targets := runAndWait(t, args)
	require.Len(t, targets, 4)

	mysql := targets["mysql-prod"]
	require.Equal(t, "100", mysql[labelVMID])
	require.Equal(t, "pve", mysql[labelNode])
	require.Equal(t, "qemu", mysql[labelType])
	require.Equal(t, "running", mysql[labelStatus])
	require.Equal(t, "databases", mysql[labelPool])
	require.Equal(t, ";mysql;prod;", mysql[labelTags])
	require.Equal(t, "4294967296", mysql[labelMaxMem])
	require.Equal(t, "2", mysql[labelMaxCPU])
	require.Equal(t, "56759", mysql[labelUptime])
	require.Equal(t, "10.0.0.10", mysql[labelIPv4])
	require.Equal(t, "2001:db8::10", mysql[labelIPv6])
	require.Equal(t, "10.0.0.10", mysql["__address__"])

	// LXC guest with a routable address.
	web := targets["web-01"]
	require.Equal(t, "lxc", web[labelType])
	require.Equal(t, "200", web[labelVMID])
	require.Equal(t, ";web;prod;", web[labelTags])
	require.Equal(t, "10.0.0.20", web[labelIPv4])
	require.Equal(t, "2001:db8::20", web[labelIPv6])
	require.Equal(t, "10.0.0.20", web["__address__"])

	// QEMU guest whose agent is unavailable degrades gracefully.
	legacy := targets["legacy-db"]
	require.Equal(t, "", legacy[labelIPv4])
	require.Equal(t, "", legacy[labelIPv6])
	require.Equal(t, "legacy-db", legacy["__address__"])
	require.Equal(t, ";mysql-old;", legacy[labelTags])

	// LXC guest with only a loopback address also degrades gracefully.
	cache := targets["cache-01"]
	require.Equal(t, "", cache[labelIPv4])
	require.Equal(t, "cache-01", cache["__address__"])
	require.Equal(t, "", cache[labelTags])
	require.NotContains(t, cache, labelPool)
}

func TestDiscoverGuestsNoResolveIP(t *testing.T) {
	ms := newMockServer(t)
	args := defaultArgs(ms.URL)
	args.ResolveIP = false

	targets := runAndWait(t, args)
	require.Len(t, targets, 4)

	mysql := targets["mysql-prod"]
	require.Equal(t, "mysql-prod", mysql["__address__"])
	require.NotContains(t, mysql, labelIPv4)
	require.NotContains(t, mysql, labelIPv6)
}

func TestDiscoverNodes(t *testing.T) {
	ms := newMockServer(t)
	args := defaultArgs(ms.URL)
	args.Role = roleNode

	targets := runAndWait(t, args)
	require.Len(t, targets, 2)

	node := targets["pve"]
	require.Equal(t, "node", node[labelType])
	require.Equal(t, "pve", node[labelNode])
	require.Equal(t, "pve", node["__address__"])
	require.Equal(t, "online", node[labelStatus])
	require.Equal(t, "32", node[labelMaxCPU])
	require.NotContains(t, node, labelVMID)
	require.NotContains(t, node, labelTags)
}

func TestDiscoverFilters(t *testing.T) {
	t.Run("type lxc", func(t *testing.T) {
		ms := newMockServer(t)
		args := defaultArgs(ms.URL)
		args.Type = typeLXC
		targets := runAndWait(t, args)
		require.Len(t, targets, 2)
		require.Contains(t, targets, "web-01")
		require.Contains(t, targets, "cache-01")
	})

	t.Run("status running", func(t *testing.T) {
		ms := newMockServer(t)
		args := defaultArgs(ms.URL)
		args.Status = "running"
		targets := runAndWait(t, args)
		require.Len(t, targets, 3)
		require.NotContains(t, targets, "legacy-db")
	})

	t.Run("node pve2", func(t *testing.T) {
		ms := newMockServer(t)
		args := defaultArgs(ms.URL)
		args.Node = []string{"pve2"}
		targets := runAndWait(t, args)
		require.Len(t, targets, 2)
		require.Contains(t, targets, "web-01")
		require.Contains(t, targets, "cache-01")
	})
}

func TestAuthHeader(t *testing.T) {
	ms := newMockServer(t)
	_ = runAndWait(t, defaultArgs(ms.URL))
	require.Equal(t, "PVEAPIToken="+testToken, ms.authHeader())
}

func TestGetResourcesErrorPaths(t *testing.T) {
	t.Run("non-2xx", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()

		cli, err := newClient(defaultArgs(srv.URL))
		require.NoError(t, err)
		_, err = cli.getResources(context.Background(), roleGuest)
		require.ErrorContains(t, err, "unexpected status 500")
	})

	t.Run("malformed json", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("not json"))
		}))
		defer srv.Close()

		cli, err := newClient(defaultArgs(srv.URL))
		require.NoError(t, err)
		_, err = cli.getResources(context.Background(), roleGuest)
		require.ErrorContains(t, err, "failed to decode response")
	})
}

func TestResolveIPGracefulDegradation(t *testing.T) {
	ms := newMockServer(t)
	cli, err := newClient(defaultArgs(ms.URL))
	require.NoError(t, err)

	// vmid 101's agent endpoint returns 500; resolveIP must surface the error
	// to the caller for logging but never panic or return a partial IP.
	v4, v6, err := cli.resolveIP(context.Background(), resource{Type: typeQEMU, Node: "pve", VMID: 101})
	require.Error(t, err)
	require.Empty(t, v4)
	require.Empty(t, v6)
}

// TestResolveIPEmptyOnLoopbackOnly checks that a successful lookup with no
// routable address returns empty IPs and no error, and that IP-resolution
// requests carry the same Authorization header as inventory requests.
func TestResolveIPEmptyOnLoopbackOnly(t *testing.T) {
	ms := newMockServer(t)
	cli, err := newClient(defaultArgs(ms.URL))
	require.NoError(t, err)

	v4, v6, err := cli.resolveIP(context.Background(), resource{Type: typeLXC, Node: "pve2", VMID: 201})
	require.NoError(t, err)
	require.Empty(t, v4)
	require.Empty(t, v6)
	require.Equal(t, "PVEAPIToken="+testToken, ms.authHeader())
}

// TestGetResourcesFractionalMaxCPU is a regression test: the Proxmox API types
// maxcpu as a JSON number, so a fractional value must decode without failing the
// whole refresh and must render without a spurious decimal for whole numbers.
func TestGetResourcesFractionalMaxCPU(t *testing.T) {
	const fixture = `{"data":[
	  {"id":"lxc/202","vmid":202,"name":"frac","node":"pve2","type":"lxc","status":"running","tags":"","maxmem":536870912,"maxcpu":1.5,"uptime":50},
	  {"id":"lxc/203","vmid":203,"name":"whole","node":"pve2","type":"lxc","status":"running","tags":"","maxmem":536870912,"maxcpu":2,"uptime":50}
	]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(fixture))
	}))
	defer srv.Close()

	cli, err := newClient(defaultArgs(srv.URL))
	require.NoError(t, err)
	resources, err := cli.getResources(context.Background(), roleGuest)
	require.NoError(t, err)
	require.Len(t, resources, 2)

	require.Equal(t, "1.5", labelsForResource(resources[0])[labelMaxCPU])
	require.Equal(t, "2", labelsForResource(resources[1])[labelMaxCPU])
}

func TestRunStopsOnContextCancel(t *testing.T) {
	ms := newMockServer(t)

	tc, err := componenttest.NewControllerFromID(nil, "discovery.proxmox")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- tc.Run(ctx, defaultArgs(ms.URL))
	}()

	require.NoError(t, tc.WaitExports(5*time.Second))
	cancel()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after context cancellation")
	}
}

func TestUpdateRefreshes(t *testing.T) {
	ms := newMockServer(t)

	tc, err := componenttest.NewControllerFromID(nil, "discovery.proxmox")
	require.NoError(t, err)

	go func() {
		_ = tc.Run(componenttest.TestContext(t), defaultArgs(ms.URL))
	}()
	require.NoError(t, tc.WaitExports(5*time.Second))
	require.Len(t, tc.Exports().(discovery.Exports).Targets, 4)

	// Narrow the inventory via an updated pre-filter and confirm a fresh export.
	updated := defaultArgs(ms.URL)
	updated.Type = typeQEMU
	require.NoError(t, tc.Update(updated))

	require.NoError(t, tc.WaitExports(5*time.Second))
	require.Len(t, tc.Exports().(discovery.Exports).Targets, 2)
}

// TestSecretNotLogged asserts the API token's secret never appears in component
// logs, refresh errors, or rendered target output.
func TestSecretNotLogged(t *testing.T) {
	// Point at a closed server so every refresh fails and the error is logged.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	addr := srv.URL
	srv.Close()

	var buf bytes.Buffer
	logger := log.NewLogfmtLogger(log.NewSyncWriter(&buf))

	tc := componenttest.NewControllerFromReg(logger, mustRegistration(t))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = tc.Run(ctx, defaultArgs(addr))

	require.NotContains(t, buf.String(), testSecret, "secret leaked into logs")

	// Direct client error path must not contain the secret either.
	cli, err := newClient(defaultArgs(addr))
	require.NoError(t, err)
	_, err = cli.getResources(context.Background(), roleGuest)
	require.Error(t, err)
	require.NotContains(t, err.Error(), testSecret, "secret leaked into error")

	// Rendered targets must not carry the secret.
	target := discovery.NewTargetFromMap(labelsForResource(resource{Type: typeQEMU, VMID: 1, Name: "vm", Node: "pve"}))
	require.NotContains(t, target.String(), testSecret)
}

func mustRegistration(t *testing.T) component.Registration {
	t.Helper()
	reg, ok := component.Get("discovery.proxmox")
	require.True(t, ok)
	return reg
}
