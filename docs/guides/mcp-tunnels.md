---
page_title: "MCP tunnels: creation, import, and token rotation"
subcategory: ""
description: |-
  Manage private MCP tunnel definitions and publish their one-time credentials to a secret manager.
---

# MCP tunnels

An MCP tunnel definition controls which private destinations an agent may reach.
An Obot Admin or Owner creates the definition, Terraform captures its one-time
token, and the agent connects using that token. Creating the definition does
not wait for an agent: the agent needs the token produced by apply.

`obot_mcp_tunnel` manages the definition and explicit token rotation.
`data.obot_mcp_tunnel` reads one definition by ID; `data.obot_mcp_tunnels`
lists definitions sorted by ID. Data sources return metadata and a non-secret
`token_preview`. Obot stores a digest and preview and cannot return a complete
token through GET or LIST. A data source cannot recover a token for export.

## Create and publish a token

Configure the Obot provider with an API-scoped key. Configure the AWS or Vault
provider separately with credentials authorized to write the destination.
These are module examples; declare the `obot-platform/obot` provider source
in your root configuration. The Obot provider does not call your secret manager.

For AWS Secrets Manager:

```terraform
resource "obot_mcp_tunnel" "customer" {
  display_name           = "Customer private network"
  allowed_urls           = ["https://mcp.internal.example/mcp"]
  token_rotation_version = 0
}

resource "aws_secretsmanager_secret" "tunnel" {
  name = "obot/customer/mcp-tunnel"
}

resource "aws_secretsmanager_secret_version" "tunnel" {
  secret_id     = aws_secretsmanager_secret.tunnel.id
  secret_string = obot_mcp_tunnel.customer.token

  lifecycle {
    precondition {
      condition     = obot_mcp_tunnel.customer.token != null
      error_message = "The tunnel token is unavailable. Explicitly increase token_rotation_version to rotate and capture a new token before publishing it."
    }
  }
}
```

For an existing Vault KV v2 mount:

```terraform
resource "obot_mcp_tunnel" "customer" {
  display_name           = "Customer private network"
  allowed_urls           = ["https://mcp.internal.example/mcp"]
  token_rotation_version = 0
}

# Configure the Vault provider and an existing KV v2 mount named "secret".
resource "vault_kv_secret_v2" "tunnel" {
  mount     = "secret"
  name      = "obot/customer/mcp-tunnel"
  data_json = jsonencode({ token = obot_mcp_tunnel.customer.token })

  lifecycle {
    precondition {
      condition     = obot_mcp_tunnel.customer.token != null
      error_message = "The tunnel token is unavailable. Explicitly increase token_rotation_version to rotate and capture a new token before publishing it."
    }
  }
}
```

See the destination providers' references for
[AWS secret versions](https://registry.terraform.io/providers/hashicorp/aws/latest/docs/resources/secretsmanager_secret_version)
and [Vault KV v2 secrets](https://registry.terraform.io/providers/hashicorp/vault/latest/docs/resources/kv_secret_v2).
Use one destination example per tunnel. Neither destination is exercised by
the Obot acceptance suite; those integrations need your own accounts and permissions.

Run `terraform plan` and `terraform apply`. After successful publication,
have the agent retrieve the secret through its own AWS or Vault identity and
set `OBOT_TUNNEL_TOKEN`. Set `OBOT_BASE_URL` to the Obot application or API URL
and run `obot tunnel`. This credential is separate from the provider's
API-scoped `OBOT_TOKEN`; a tunnel token cannot manage Obot resources.

For example, when using the AWS example and AWS CLI:

```shell
export OBOT_BASE_URL="https://obot.example.com/api"
export OBOT_TUNNEL_TOKEN="$(aws secretsmanager get-secret-value \
  --secret-id obot/customer/mcp-tunnel --query SecretString --output text)"
obot tunnel
```

For a quick start or a host where you run Terraform yourself, the resource
also provides the ready-to-run commands the Obot UI shows after creation or
rotation: `command` uses an installed Obot CLI, and `docker_command` runs the
`ghcr.io/obot-platform/obot` image. Both contain the complete token, so they
are sensitive, stored in state, and null whenever `token` is null, such as
after import or an external rotation. They use the provider's `base_url`,
normalized to end in `/api`, and refresh rebuilds them when `base_url`
changes; if agents reach Obot at a different address, build the command from
`token` instead.

```terraform
output "tunnel_command" {
  value     = obot_mcp_tunnel.customer.docker_command
  sensitive = true
}
```

```shell
terraform output -raw tunnel_command
```

The image tag is the Obot server version, without build metadata, when the
token is captured. For development builds it is `main`, as in the Obot UI.
When the provider cannot read the version it also uses `main`, and apply
shows a warning. Refresh does not update
the tag after an Obot upgrade; the next rotation does, as does a refresh after
`base_url` changes, which rebuilds both commands. `terraform output -raw`
prints the token, so do not run it in shared CI logs.

`docker_command` runs the agent in a container, so `localhost` in it means the
container. If the base URL or the MCP servers are on the Docker host, add
networking flags such as `--network host` after `docker run`. The agent sends
requests to MCP servers through any proxy set by `HTTP_PROXY` or `HTTPS_PROXY`
in its environment; add private MCP hosts to `NO_PROXY` so it reaches them
directly. An agent whose token was rotated keeps retrying until it is stopped.

## Use a tunnel with a manually managed catalog entry

Create a remote catalog entry with `obot_mcp_catalog_entry`, set its tunnel ID,
and grant access with `obot_mcp_access_rule`.

```terraform
resource "obot_mcp_tunnel" "customer" {
  display_name = "Customer private network"
  # Must allow the entry's URL, as the tunnel agent's network sees it.
  allowed_urls = ["https://mcp.internal.example/mcp"]
}

resource "obot_mcp_catalog_entry" "customer" {
  name              = "Customer knowledge base"
  short_description = "Private MCP server reached through the customer's tunnel"

  remote = {
    fixed_url = "https://mcp.internal.example/mcp"
    tunnel_id = obot_mcp_tunnel.customer.id
  }
}

resource "obot_mcp_access_rule" "customer" {
  display_name = "Customer knowledge base users"
  subjects = [{
    type = "obotGroup"
    id   = "admin"
  }]
  resources = [{
    type = "mcpServerCatalogEntry"
    id   = obot_mcp_catalog_entry.customer.id
  }]
}
```

The entry's `fixed_url` or `hostname` is the address as the tunnel agent's
network sees it, not as Obot would resolve it, because the agent makes the
request. The tunnel's `allowed_urls` must allow it: Obot checks this when the
entry is created or updated, so apply fails if the entry's URL is not allowed.
A tunneled URL must be fixed; it cannot contain `${...}` references.

Because the entry refers to the tunnel's `id`, Terraform creates the tunnel
first and deletes it last. The entry can be created before an agent connects;
users cannot reach the server until one does. While the entry exists, Obot
rejects deleting the tunnel and rejects `allowed_urls` changes that would stop
allowing the entry's URL. Change or delete the entry first.

## Assign a tunnel to a Git-synced entry

Use [`obot_mcp_tunnel_assignment`](../resources/mcp_tunnel_assignment.md) with
an Obot build that exposes the dedicated assignment API. Git defines the remote
entry, including its explicit `entryKey` and literal `remoteConfig.fixedURL`.
Terraform records the tunnel ID and the exact URL you approve.

```terraform
resource "obot_mcp_catalog_source" "team" {
  url = "https://github.com/example/mcp-catalog"
}

resource "obot_mcp_tunnel" "inventory" {
  display_name = "Inventory tunnel"
  allowed_urls = ["https://inventory.example.com/mcp"]
}

# Git defines entryKey: inventory and the same fixedURL.
resource "obot_mcp_tunnel_assignment" "inventory" {
  catalog_id   = "default"
  source_url   = obot_mcp_catalog_source.team.id
  entry_key    = "inventory"
  expected_url = "https://inventory.example.com/mcp"
  tunnel_id    = obot_mcp_tunnel.inventory.id
}
```

If Terraform manages the catalog source, referencing its ID makes the
assignment wait for source creation and sync. For a source managed elsewhere,
complete its sync first and use the exact configured HTTPS URL without userinfo
or a query string. Import any existing assignment before managing it with
Terraform. Manage each assignment from a single Terraform state.

Use a destination that Obot can already sync for a basic assignment test. On
an Obot build that also supports required-tunnel routing, set these fields in
the Git manifest to require a tunnel for this destination:

```yaml
minObotVersion: v0.30.0
remoteConfig:
  fixedURL: https://inventory.example.com/mcp
  tunnelRequired: true
```

To test the unassigned state, sync just the source first with
`terraform apply -target=obot_mcp_catalog_source.team`. Then apply the full
configuration when you are ready to create and assign the tunnel.

Start the agent with the tunnel token as described above. Verify that the
tunnel is connected and the vMCP uses the new route. For an existing manually
managed vMCP, upgrade its component snapshot to pick up the assignment.
`valid` reports whether the saved approval matches the Git URL and tunnel
policy. Check the tunnel's connection and the Obot logs if the vMCP reports
a generic initialization error. If Git changes the URL, review and update
`expected_url` explicitly.
If apply reports that Obot saved the assignment but catalog sync could not be
confirmed, request a catalog sync in Obot.

Destroying the assignment clears the approval and preserves the catalog entry
and tunnel. Before retiring a tunnel, clear its references and update or retire
any vMCP snapshots that still use it.

## Import an existing definition

First match the existing display name, description, and allowed URLs in your
resource configuration. Keep `token_rotation_version` at its baseline of 0.
Names are not unique: import using the generated ID, never a display name,
preview, or secret token.

```terraform
resource "obot_mcp_tunnel" "customer" {
  display_name = "Customer private network"
  description  = "Private MCP endpoints reached through the customer's agent"
  allowed_urls = ["https://mcp.internal.example/mcp"]

  # Increase this value to explicitly rotate and revoke the previous token.
  token_rotation_version = 0
}
```

Use an import block and review the plan before applying:

```terraform
import {
  to = obot_mcp_tunnel.customer
  id = "mt1example"
}
```

Alternatively, use CLI import:

```shell
terraform import obot_mcp_tunnel.customer mt1example
```

Import reads metadata, initializes the Terraform-local rotation counter to
zero, and warns that `token` is null. It does not rotate, replace the tunnel,
or disconnect agents. With matching configuration, the next plan has no changes.
Refresh and metadata updates preserve this null value. If you want Terraform
to manage only the definition, keep the existing agent credential and
secret-manager value under their existing management.

Do not add a token-export resource during initial adoption: its precondition
must fail while the token is null. After adopting the definition, either
continue managing the existing credential externally or explicitly rotate
and publish a new one. Never substitute `token_preview` or an empty string.

## Rotate and recover

Increase `token_rotation_version`, for example from 0 to 1, review the plan,
and apply. The planned token becomes unknown until apply. The tunnel ID stays
the same; Obot returns a new token once, immediately revokes the old credential,
and disconnects its agents. There is no overlap period. The dependent secret
resource publishes the replacement, then your agents must retrieve it and restart.
Plan for this interruption. Keep the version unchanged on subsequent applies;
decreasing it is rejected. Omitting it after raising it resets the configured
value to zero and is also rejected.

Rotation and publication are separate API operations. If publication fails
after a successful rotation, the captured token remains in Terraform state.
Fix the destination and apply again with the same rotation version. If the
one-time rotation response itself is lost, Obot cannot recover that secret;
refresh and explicitly rotate again after investigating the failure.

Metadata changes and refresh preserve a captured token while its preview
matches Obot. If another actor rotates the credential, refresh clears the
stale token to null and warns. A secret-export precondition then prevents
overwriting the destination with an invalid credential. Increase the rotation
version to regain control, or keep the replacement credential externally managed.

Reimporting a tunnel cannot reconstruct either its token or its previous local
rotation counter. Adoption starts at zero again. Do not reuse a configuration
with a higher version unless you intend another rotation.

## State and deletion

`token`, `command`, and `docker_command` are sensitive so normal Terraform
output redacts them, but the complete token remains in state and saved plans. Use a protected backend with access
controls and encryption. Do not commit state or print tokens in CI logs.
Writing to AWS or Vault does not remove the Obot token from Terraform state.
Losing state loses this copy of the one-time token.

An empty `allowed_urls` set denies all destinations. Rules support at most one
wildcard at the beginning or end. Terraform treats them as a set, so ordering
does not cause changes. Updates happen in place. Obot rejects narrowing an
allowlist when existing catalog entries would become invalid, and rejects
deletion while catalog entries reference the tunnel. Remove those references
first. A rejected operation retains Terraform state so you can resolve the
dependency and retry.

`terraform plan -destroy` previews removal; `terraform destroy` performs it.
Deleting the tunnel invalidates its credential and disconnects agents.
Removing it externally makes the next apply create a new definition and token.
