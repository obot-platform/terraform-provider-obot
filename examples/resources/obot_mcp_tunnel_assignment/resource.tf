resource "obot_mcp_catalog_source" "team" {
  url = "https://github.com/example/mcp-catalog/tree/main/catalog"
}

resource "obot_mcp_tunnel" "private_network" {
  display_name = "Private network"
  allowed_urls = ["https://inventory.internal.example/mcp"]
}

# Git defines entryKey: inventory and the same fixedURL.
# For a private destination, Git also sets tunnelRequired: true and minObotVersion.
resource "obot_mcp_tunnel_assignment" "inventory" {
  catalog_id   = "default"
  source_url   = obot_mcp_catalog_source.team.id
  entry_key    = "inventory"
  expected_url = "https://inventory.internal.example/mcp"
  tunnel_id    = obot_mcp_tunnel.private_network.id
}
