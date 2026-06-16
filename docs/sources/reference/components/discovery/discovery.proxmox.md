---
canonical: https://grafana.com/docs/alloy/latest/reference/components/discovery/discovery.proxmox/
aliases:
  - ../discovery.proxmox/ # /docs/alloy/latest/reference/components/discovery.proxmox/
description: Learn about discovery.proxmox
labels:
  products:
    - oss
  tags:
    - text: Community
      tooltip: This component is developed, maintained, and supported by the Alloy user community.
title: discovery.proxmox
---

# `discovery.proxmox`

{{< docs/shared lookup="stability/community.md" source="alloy" version="<ALLOY_VERSION>" >}}

`discovery.proxmox` discovers [Proxmox VE][] virtual machines, LXC containers, and cluster nodes, and exposes them as scrape targets.

The component emits one target per discovered guest or node, each carrying rich `__meta_proxmox_*` metadata.
It doesn't filter targets or assign a metrics port itself: you select and address targets downstream with [`discovery.relabel`][discovery.relabel], which lets different guests expose different exporters on different ports.

[Proxmox VE]: https://www.proxmox.com/en/proxmox-virtual-environment
[discovery.relabel]: ../discovery.relabel/

## Usage

```alloy
discovery.proxmox "<LABEL>" {
  host      = "<PROXMOX_HOST>"
  api_token = sys.env("PVE_TOKEN")
}
```

## Arguments

You can use the following arguments with `discovery.proxmox`:

| Name               | Type           | Description                                                            | Default   | Required |
| ------------------ | -------------- | --------------------------------------------------------------------- | --------- | -------- |
| `host`             | `string`       | Proxmox VE host. A bare hostname, `host:port`, or full base URL.       |           | yes      |
| `api_token`        | `secret`       | API token in the form `user@realm!tokenid=secret`.                     |           | yes      |
| `port`             | `number`       | API port to use when `host` doesn't already include one.               | `8006`    | no       |
| `refresh_interval` | `duration`     | Frequency to refresh the list of targets.                              | `"60s"`   | no       |
| `role`             | `string`       | What to discover: `"guest"` or `"node"`.                               | `"guest"` | no       |
| `resolve_ip`       | `bool`         | Resolve each guest's IP address so the target is reachable.            | `false`   | no       |
| `node`             | `list(string)` | Only discover resources on these nodes.                                |           | no       |
| `type`             | `string`       | Only discover guests of this type: `"qemu"` or `"lxc"`.                |           | no       |
| `status`           | `string`       | Only discover resources with this status: `running`, `stopped`, `paused`, `online`, or `offline`. |           | no       |

The `host` argument accepts a bare hostname (`pve.example.com`), a `host:port` pair, or a full base URL (`https://pve.example.com:8006`).
When no scheme is present, `https` is assumed, and when no port is present, `port` is appended.

Authentication uses a Proxmox API token only.
The token belongs to a dedicated, least-privilege user, requires no CSRF token, and doesn't expire by default.
Refer to [Set up a Proxmox API token](#set-up-a-proxmox-api-token) for instructions on creating one.

When `role` is `"guest"`, the component discovers QEMU virtual machines and LXC containers.
When `role` is `"node"`, it discovers the cluster nodes.

The `node`, `type`, and `status` arguments are an optional convenience to scope the discovered inventory.
The component applies them to the inventory returned by the Proxmox API.
The primary selection of targets is expected to happen downstream with [`discovery.relabel`][discovery.relabel].

### IP resolution

The Proxmox cluster inventory doesn't include guest IP addresses.
When `resolve_ip` is `true`, the component performs an extra lookup per guest to find a routable address:

* For QEMU virtual machines, it queries the guest-agent network interfaces. This only works when the [QEMU guest agent][] is installed and running in the VM.
* For LXC containers, it queries the container's interfaces.

The component prefers the first non-loopback, non-link-local IPv4 address reported, and also records the first such IPv6 address.
IP resolution degrades gracefully: if an address can't be resolved, for example because the guest agent isn't running, the component sets `__meta_proxmox_ipv4` to an empty string and uses the guest name as the address, without failing the refresh.

[QEMU guest agent]: https://pve.proxmox.com/wiki/Qemu-guest-agent

## Blocks

You can use the following block with `discovery.proxmox`:

| Block                      | Description                                            | Required |
| -------------------------- | ------------------------------------------------------ | -------- |
| [`tls_config`][tls_config] | Configure TLS settings for connecting to the endpoint. | no       |

[tls_config]: #tls_config

### `tls_config`

The `tls_config` block configures TLS settings for connecting to the Proxmox API.
Set `insecure_skip_verify` to `true` when the cluster uses a self-signed certificate.

{{< docs/shared lookup="reference/components/tls-config-block.md" source="alloy" version="<ALLOY_VERSION>" >}}

## Exported fields

The following fields are exported and can be referenced by other components:

| Name      | Type                | Description                                  |
| --------- | ------------------- | -------------------------------------------- |
| `targets` | `list(map(string))` | The set of targets discovered from Proxmox. |

Each target includes the following labels:

* `__address__`: The resolved guest IP when `resolve_ip` is `true` and an address is found, otherwise the guest or node name. No service port is appended.
* `__meta_proxmox_vmid`: The numeric ID of the guest. Not set for nodes.
* `__meta_proxmox_name`: The name of the guest, or the node name when `role` is `"node"`.
* `__meta_proxmox_node`: The cluster node that hosts the guest, or the node itself.
* `__meta_proxmox_type`: The resource type: `qemu`, `lxc`, or `node`.
* `__meta_proxmox_status`: The status of the resource, such as `running`, `stopped`, or `online`.
* `__meta_proxmox_pool`: The resource pool the guest belongs to, if any.
* `__meta_proxmox_tags`: The guest's tags, joined and surrounded by semicolons, for example `;mysql;prod;`. Not set for nodes.
* `__meta_proxmox_ipv4`: The resolved IPv4 address. Only set when `resolve_ip` is `true`.
* `__meta_proxmox_ipv6`: The resolved IPv6 address. Only set when `resolve_ip` is `true`.
* `__meta_proxmox_maxmem`: The maximum memory of the resource, in bytes.
* `__meta_proxmox_maxcpu`: The number of CPUs assigned to the resource. May be fractional for CPU-limited guests.
* `__meta_proxmox_uptime`: The uptime of the resource, in seconds.

The `__meta_proxmox_tags` value is surrounded by semicolons so a relabel rule can match a whole tag without colliding with substrings.
For example, a `keep` rule with the regular expression `.*;mysql;.*` matches a guest tagged `mysql` but not one tagged `mysql-old`.

## Component health

`discovery.proxmox` is only reported as unhealthy when given an invalid configuration.
A failed refresh, for example because the Proxmox API is temporarily unavailable, is logged, and the component retains its last set of healthy targets.

## Debug information

`discovery.proxmox` doesn't expose any component-specific debug information.

## Debug metrics

`discovery.proxmox` doesn't expose any component-specific debug metrics.

## Set up a Proxmox API token

`discovery.proxmox` authenticates with a Proxmox API token that belongs to a dedicated, least-privilege user.
Run the following [`pveum`][pveum] commands on a Proxmox node as `root`:

```bash
# Create a custom role limited to read-only discovery.
# VM.Audit lists guests. Add VM.GuestAgent.Audit to resolve QEMU guest IPs
# (resolve_ip = true) and Sys.Audit to discover nodes (role = "node").
pveum role add AlloyDiscovery --privs "VM.Audit,VM.GuestAgent.Audit,Sys.Audit"

# Create a dedicated service-account user.
pveum user add alloy@pve

# Grant the role to the user at the datacenter root.
pveum acl modify / --user alloy@pve --role AlloyDiscovery

# Create an API token for the user. The token secret is printed only once.
pveum user token add alloy@pve discovery --privsep 1

# Grant the role to the token as well, since the token uses privilege separation.
pveum acl modify / --token 'alloy@pve!discovery' --role AlloyDiscovery
```

{{< admonition type="warning" >}}
The token secret is shown only once, when you create it. Store it as a secret, for example in an environment variable or a secrets manager. The full token has the form `alloy@pve!discovery=<secret>`.
{{< /admonition >}}

`VM.GuestAgent.Audit` is available in Proxmox VE 9 and later.
On earlier releases, use `VM.Monitor` instead to resolve QEMU guest IP addresses.

[pveum]: https://pve.proxmox.com/pve-docs/pveum.1.html

## Examples

This example discovers all guests, keeps only those tagged `mysql`, builds the address from the discovered IP and the `mysqld_exporter` port, and scrapes them:

```alloy
discovery.proxmox "pve" {
  host       = sys.env("PVE_HOST")
  api_token  = sys.env("PVE_TOKEN")
  resolve_ip = true
}

discovery.relabel "mysql" {
  targets = discovery.proxmox.pve.targets

  // Keep only guests tagged "mysql".
  rule {
    source_labels = ["__meta_proxmox_tags"]
    regex         = ".*;mysql;.*"
    action        = "keep"
  }

  // Build the address from the discovered IP and the mysqld_exporter port.
  rule {
    source_labels = ["__meta_proxmox_ipv4"]
    target_label  = "__address__"
    replacement   = "$1:9104"
  }
}

prometheus.scrape "mysql" {
  targets    = discovery.relabel.mysql.output
  forward_to = [prometheus.remote_write.default.receiver]
}

prometheus.remote_write "default" {
  endpoint {
    url = "<PROMETHEUS_REMOTE_WRITE_URL>"
  }
}
```

Replace the following:

* _`<PROMETHEUS_REMOTE_WRITE_URL>`_: The URL of the Prometheus remote_write-compatible server to send metrics to.

Set the `PVE_HOST` and `PVE_TOKEN` environment variables before you run {{< param "PRODUCT_NAME" >}}, for example `PVE_HOST=https://pve.example.com:8006` and `PVE_TOKEN='alloy@pve!discovery=<secret>'`.

`discovery.proxmox` is a community component, so you must run {{< param "PRODUCT_NAME" >}} with the `--feature.community-components.enabled` flag:

```bash
alloy run config.alloy --feature.community-components.enabled
```

<!-- START GENERATED COMPATIBLE COMPONENTS -->

## Compatible components

`discovery.proxmox` has exports that can be consumed by the following components:

- Components that consume [Targets](../../../compatibility/#targets-consumers)

{{< admonition type="note" >}}
Connecting some components may not be sensible or components may require further configuration to make the connection work correctly.
Refer to the linked documentation for more details.
{{< /admonition >}}

<!-- END GENERATED COMPATIBLE COMPONENTS -->
