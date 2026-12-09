// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
	"github.com/obot-platform/terraform-provider-obot/internal/client"
)

const tunnelAssignmentAddress = "obot_mcp_tunnel_assignment.test"

// testAccTunnelAssignmentFixture returns the fixture source serving a remote
// entry with entryKey tunnel-tool, its fixedURL, and the file that holds it.
// It skips when the server has no tunnel assignment API.
func testAccTunnelAssignmentFixture(t *testing.T) (source, url, file string) {
	t.Helper()
	testAccDefaultsPreCheck(t)
	source, url, file = os.Getenv("OBOT_TEST_CATALOG_TUNNEL_SOURCE"), os.Getenv("OBOT_TEST_CATALOG_TUNNEL_URL"), os.Getenv("OBOT_TEST_CATALOG_TUNNEL_FILE")
	if source == "" || url == "" || file == "" {
		t.Fatal("tunnel catalog fixtures are required; use make test-acceptance-fresh")
	}
	// An older server does not route the path, and its router answers with Go's
	// standard not-found body. Skip only then: any other answer means the API
	// exists, so the tests run and a rewording or failure cannot hide as a skip.
	_, err := testAccTunnelClient(t).GetTunnelAssignment(t.Context(), client.TunnelAssignmentKey{
		CatalogID: "default", SourceURL: source, EntryKey: "tunnel-tool",
	})
	var httpErr *client.HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound && strings.Contains(httpErr.Message, "404 page not found") {
		t.Skip("Obot has no tunnel assignment API")
	}
	// The fixture source is not configured yet, so the API reports no entry.
	if !client.IsNotFound(err) {
		t.Fatalf("probing the tunnel assignment API: expected not found, got %v", err)
	}
	original, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.WriteFile(file, original, 0o600); err != nil {
			t.Error(err)
		}
	})
	return source, url, file
}

// testAccTunnelAssignmentConfig assigns tunnel "a" or "b" to the fixture entry.
// Each tunnel allows its own list of URLs.
func testAccTunnelAssignmentConfig(source, expected, tunnel, aURLs, bURLs string) string {
	return fmt.Sprintf(`provider "obot" {}
resource "obot_mcp_catalog_source" "tunnel" { url = %q }
resource "obot_mcp_tunnel" "a" {
  display_name = "Assignment A"
  allowed_urls = %s
}
resource "obot_mcp_tunnel" "b" {
  display_name = "Assignment B"
  allowed_urls = %s
}
resource "obot_mcp_tunnel_assignment" "test" {
  catalog_id   = "default"
  source_url   = obot_mcp_catalog_source.tunnel.id
  entry_key    = "tunnel-tool"
  expected_url = %q
  tunnel_id    = obot_mcp_tunnel.%s.id
}
`, source, aURLs, bURLs, expected, tunnel)
}

func testAccTunnelAssignmentState(valid bool, current string) []statecheck.StateCheck {
	var reason knownvalue.Check = knownvalue.Null()
	if !valid {
		reason = knownvalue.NotNull()
	}
	return []statecheck.StateCheck{
		statecheck.ExpectKnownValue(tunnelAssignmentAddress, tfjsonpath.New("valid"), knownvalue.Bool(valid)),
		statecheck.ExpectKnownValue(tunnelAssignmentAddress, tfjsonpath.New("current_url"), knownvalue.StringExact(current)),
		statecheck.ExpectKnownValue(tunnelAssignmentAddress, tfjsonpath.New("invalid_reason"), reason),
	}
}

// testAccTunnelAssignmentSaved checks Obot's saved approval, independent of state.
func testAccTunnelAssignmentSaved(t *testing.T, source, tunnel, expected string) resource.TestCheckFunc {
	t.Helper()
	return func(state *terraform.State) error {
		tunnelID := state.RootModule().Resources["obot_mcp_tunnel."+tunnel].Primary.ID
		saved, err := testAccTunnelClient(t).GetTunnelAssignment(t.Context(), client.TunnelAssignmentKey{
			CatalogID: "default", SourceURL: source, EntryKey: "tunnel-tool",
		})
		if err != nil {
			return err
		}
		want := client.TunnelAssignmentInput{TunnelID: tunnelID, ExpectedURL: expected}
		if saved.TunnelAssignmentInput != want {
			return fmt.Errorf("saved assignment = %v, want %v", saved, want)
		}
		return nil
	}
}

// testAccTunnelAssignmentMoveURL changes the entry's Git fixedURL and waits for a sync.
func testAccTunnelAssignmentMoveURL(t *testing.T, file, from, to string) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(strings.ReplaceAll(string(data), from, to)), 0o600); err != nil {
		t.Fatal(err)
	}
	conn := testAccTunnelClient(t)
	ctx, cancel := context.WithTimeout(t.Context(), client.CatalogEditTimeout)
	defer cancel()
	current, err := conn.WaitCatalogIdle(ctx, "default")
	if err != nil {
		t.Fatal(err)
	}
	result, err := conn.RefreshCatalog(ctx, "default", current.LastSynced)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.SyncErrors) > 0 {
		t.Fatalf("catalog sync failed: %v", result.SyncErrors)
	}
}

func TestAccMCPTunnelAssignment_lifecycle(t *testing.T) {
	source, url, file := testAccTunnelAssignmentFixture(t)
	moved := url + "-moved"
	only := func(urls ...string) string { return `["` + strings.Join(urls, `", "`) + `"]` }
	elsewhere := only("https://elsewhere.example.com/mcp")
	var bID string

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(state *terraform.State) error {
			_, err := testAccTunnelClient(t).GetTunnelAssignment(t.Context(), client.TunnelAssignmentKey{
				CatalogID: "default", SourceURL: source, EntryKey: "tunnel-tool",
			})
			if !client.IsNotFound(err) {
				return fmt.Errorf("assignment still exists or absence could not be verified: %v", err)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				// An expected URL that differs from Git is refused without saving anything.
				Config:      testAccTunnelAssignmentConfig(source, moved, "a", only(url, moved), elsewhere),
				ExpectError: regexp.MustCompile(`expectedURL must match the\s+current Git catalog entry\s+fixedURL`),
			},
			{
				// A tunnel whose allowlist omits the URL is refused.
				Config:      testAccTunnelAssignmentConfig(source, url, "b", only(url), elsewhere),
				ExpectError: regexp.MustCompile(`(?s)Error Saving MCP Tunnel Assignment.*400`),
			},
			{
				Config:            testAccTunnelAssignmentConfig(source, url, "a", only(url), elsewhere),
				ConfigStateChecks: testAccTunnelAssignmentState(true, url),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(tunnelAssignmentAddress, "id", "default|tunnel-tool|"+source),
					testAccTunnelAssignmentSaved(t, source, "a", url),
				),
			},
			{
				ResourceName:      tunnelAssignmentAddress,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				ResourceName:    tunnelAssignmentAddress,
				ImportState:     true,
				ImportStateKind: resource.ImportBlockWithResourceIdentity,
			},
			{
				// Switching tunnels updates the assignment in place.
				Config: testAccTunnelAssignmentConfig(source, url, "b", only(url), only(url)),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(tunnelAssignmentAddress, plancheck.ResourceActionUpdate),
				}},
				ConfigStateChecks: testAccTunnelAssignmentState(true, url),
				Check: resource.ComposeTestCheckFunc(
					testAccTunnelAssignmentSaved(t, source, "b", url),
					func(state *terraform.State) error {
						bID = state.RootModule().Resources["obot_mcp_tunnel.b"].Primary.ID
						return nil
					},
				),
			},
			{
				// Obot refuses to narrow a tunnel that a current assignment depends on.
				Config:      testAccTunnelAssignmentConfig(source, url, "b", only(url), elsewhere),
				ExpectError: regexp.MustCompile(`(?s)allowedURLs would no\s+longer allow.*saved\s+assignment`),
			},
			{
				// Nor can the tunnel be deleted out from under the assignment.
				PreConfig: func() {
					err := testAccTunnelClient(t).DeleteTunnel(t.Context(), bID)
					if err == nil {
						t.Fatal("Obot deleted a tunnel that a current assignment depends on")
					}
					t.Logf("tunnel delete refused as expected: %v", err)
				},
				Config:            testAccTunnelAssignmentConfig(source, url, "b", only(url), only(url)),
				ConfigStateChecks: testAccTunnelAssignmentState(true, url),
			},
			{
				// Git moves the entry. The saved approval stays, reported invalid, and
				// nothing is planned: approving a destination is an explicit change.
				PreConfig:         func() { testAccTunnelAssignmentMoveURL(t, file, url, moved) },
				Config:            testAccTunnelAssignmentConfig(source, url, "b", only(url), only(url)),
				ConfigStateChecks: testAccTunnelAssignmentState(false, moved),
				Check:             testAccTunnelAssignmentSaved(t, source, "b", url),
			},
			{
				// Approving the new destination makes it valid again.
				Config:            testAccTunnelAssignmentConfig(source, moved, "b", only(url), only(url, moved)),
				ConfigStateChecks: testAccTunnelAssignmentState(true, moved),
				Check:             testAccTunnelAssignmentSaved(t, source, "b", moved),
			},
		},
	})
}

// An assignment saved outside Terraform must be imported, not overwritten.
func TestAccMCPTunnelAssignment_existing(t *testing.T) {
	source, url, _ := testAccTunnelAssignmentFixture(t)
	config := fmt.Sprintf(`provider "obot" {}
resource "obot_mcp_catalog_source" "tunnel" { url = %q }
resource "obot_mcp_tunnel" "a" {
  display_name = "Existing assignment"
  allowed_urls = [%q]
}
`, source, url)
	key := client.TunnelAssignmentKey{CatalogID: "default", SourceURL: source, EntryKey: "tunnel-tool"}
	assignment := config + fmt.Sprintf(`resource "obot_mcp_tunnel_assignment" "test" {
  catalog_id   = "default"
  source_url   = obot_mcp_catalog_source.tunnel.id
  entry_key    = "tunnel-tool"
  expected_url = %q
  tunnel_id    = obot_mcp_tunnel.a.id
}
`, url)

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: func(state *terraform.State) error {
					_, err := testAccTunnelClient(t).PutTunnelAssignment(t.Context(), key, client.TunnelAssignmentInput{
						TunnelID: state.RootModule().Resources["obot_mcp_tunnel.a"].Primary.ID, ExpectedURL: url,
					})
					return err
				},
			},
			{
				Config:      assignment,
				ExpectError: regexp.MustCompile(`MCP Tunnel Assignment Already Exists`),
			},
			{
				Config:             assignment,
				ResourceName:       tunnelAssignmentAddress,
				ImportState:        true,
				ImportStateId:      "default|tunnel-tool|" + source,
				ImportStatePersist: true,
			},
			{
				Config: assignment,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectEmptyPlan(),
				}},
				ConfigStateChecks: testAccTunnelAssignmentState(true, url),
			},
		},
	})
}
