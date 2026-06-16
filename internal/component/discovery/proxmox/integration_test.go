//go:build integration

package proxmox

import (
	"context"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/alloy/internal/component/discovery"
	"github.com/grafana/alloy/internal/runtime/componenttest"
	"github.com/grafana/alloy/syntax/alloytypes"
)

// liveArgs builds Arguments from the PVE_* environment variables, skipping the
// test when credentials are not available so the default test run and CI stay
// green without a cluster.
func liveArgs(t *testing.T) Arguments {
	t.Helper()

	host := os.Getenv("PVE_HOST")
	token := os.Getenv("PVE_TOKEN")
	if host == "" || token == "" {
		t.Skip("PVE_HOST and PVE_TOKEN must be set to run the Proxmox integration test")
	}

	args := DefaultArguments
	args.Host = host
	args.APIToken = alloytypes.Secret(token)
	if strings.EqualFold(os.Getenv("PVE_INSECURE_SKIP_VERIFY"), "true") {
		args.TLSConfig.InsecureSkipVerify = true
	}
	return args
}

// TestIntegrationGuests runs the real component against the live cluster and
// asserts that the discovered targets match the inventory returned by the API.
func TestIntegrationGuests(t *testing.T) {
	args := liveArgs(t)
	args.ResolveIP = true

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Fetch the inventory directly to cross-check the component output.
	cli, err := newClient(args)
	require.NoError(t, err)
	resources, err := cli.getResources(ctx, roleGuest)
	require.NoError(t, err, "failed to query the live cluster; check PVE_HOST/PVE_TOKEN and TLS settings")
	require.NotEmpty(t, resources, "the live cluster returned no guests")

	expected := map[string]resource{}
	var qemu, lxc int
	for _, r := range resources {
		expected[strconv.Itoa(r.VMID)] = r
		switch r.Type {
		case typeQEMU:
			qemu++
		case typeLXC:
			lxc++
		}
	}

	// Run the component and collect its targets.
	tc, err := componenttest.NewControllerFromID(nil, "discovery.proxmox")
	require.NoError(t, err)
	go func() { _ = tc.Run(componenttest.TestContext(t), args) }()
	require.NoError(t, tc.WaitExports(60*time.Second))

	targets := tc.Exports().(discovery.Exports).Targets
	require.Len(t, targets, len(expected), "component target count must match the API inventory")

	var sampleLabels []string
	for _, target := range targets {
		m := target.AsMap()
		vmid := m[labelVMID]
		exp, ok := expected[vmid]
		require.True(t, ok, "unexpected vmid %q in component targets", vmid)

		require.Equal(t, exp.Name, m[labelName])
		require.Equal(t, exp.Node, m[labelNode])
		require.Equal(t, exp.Type, m[labelType])
		require.Equal(t, exp.Status, m[labelStatus])
		require.Contains(t, []string{typeQEMU, typeLXC}, m[labelType])
		require.NotEmpty(t, m[labelNode])

		if sampleLabels == nil {
			for k := range m {
				sampleLabels = append(sampleLabels, k)
			}
			sort.Strings(sampleLabels)
		}
	}

	// Summary; label keys only, so cluster inventory detail is not dumped.
	t.Logf("live cluster: %d guests (%d qemu, %d lxc); target label keys: %v", len(targets), qemu, lxc, sampleLabels)
}

// TestIntegrationNodes verifies node discovery against the live cluster.
func TestIntegrationNodes(t *testing.T) {
	args := liveArgs(t)
	args.Role = roleNode

	tc, err := componenttest.NewControllerFromID(nil, "discovery.proxmox")
	require.NoError(t, err)
	go func() { _ = tc.Run(componenttest.TestContext(t), args) }()
	require.NoError(t, tc.WaitExports(60*time.Second))

	targets := tc.Exports().(discovery.Exports).Targets
	require.NotEmpty(t, targets, "the live cluster returned no nodes")
	for _, target := range targets {
		m := target.AsMap()
		require.Equal(t, typeNode, m[labelType])
		require.NotEmpty(t, m[labelNode])
	}
	t.Logf("live cluster: %d node(s)", len(targets))
}
