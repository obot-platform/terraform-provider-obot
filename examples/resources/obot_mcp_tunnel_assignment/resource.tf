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
