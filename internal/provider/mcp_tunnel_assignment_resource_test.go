// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"slices"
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
// It skips on Obot older than v0.30.0.
func testAccTunnelAssignmentFixture(t *testing.T) (source, url, file string) {
	t.Helper()
	testAccDefaultsPreCheck(t)
	source, url, file = os.Getenv("OBOT_TEST_CATALOG_TUNNEL_SOURCE"), os.Getenv("OBOT_TEST_CATALOG_TUNNEL_URL"), os.Getenv("OBOT_TEST_CATALOG_TUNNEL_FILE")
	if source == "" || url == "" || file == "" {
		t.Fatal("tunnel catalog fixtures are required; use make test-acceptance-fresh")
	}
	// Only the version decides whether the API should exist: below v0.30.0 skip,
	// otherwise a missing API fails the run instead of hiding as a skip.
	version, err := testAccTunnelClient(t).ServerVersion(t.Context())
	if err != nil {
		t.Fatalf("reading the Obot version: %v", err)
	}
	if !tunnelAssignmentSupported(version) {
		t.Skipf("Obot %s has no tunnel assignment API; it needs %s", version, tunnelAssignmentMinVersion)
	}
	// The fixture source is not configured yet, so the API reports no entry.
	_, err = testAccTunnelClient(t).GetTunnelAssignment(t.Context(), client.TunnelAssignmentKey{
		CatalogID: "default", SourceURL: source, EntryKey: "tunnel-tool",
	})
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
	// A refused step must leave nothing behind, whatever the reason Obot gave.
	noAssignment := func() {
		_, err := testAccTunnelClient(t).GetTunnelAssignment(t.Context(), client.TunnelAssignmentKey{
			CatalogID: "default", SourceURL: source, EntryKey: "tunnel-tool",
		})
		if !client.IsNotFound(err) {
			t.Fatalf("a refused step saved an assignment, or its absence could not be verified: %v", err)
		}
	}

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
				// Tunnel "a" allows both URLs, so the mismatch is the only thing Obot can refuse.
				Config:      testAccTunnelAssignmentConfig(source, moved, "a", only(url, moved), elsewhere),
				ExpectError: regexp.MustCompile(`(?s)Error\s+Saving\s+MCP\s+Tunnel\s+Assignment.*HTTP\s+400`),
			},
			{
				// A tunnel whose allowlist omits the URL is refused.
				PreConfig:   noAssignment,
				Config:      testAccTunnelAssignmentConfig(source, url, "b", only(url), elsewhere),
				ExpectError: regexp.MustCompile(`(?s)Error\s+Saving\s+MCP\s+Tunnel\s+Assignment.*HTTP\s+400`),
			},
			{
				PreConfig:         noAssignment,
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
				Config: testAccTunnelAssignmentConfig(source, url, "b", only(url), elsewhere),
				// Obot's refusal names the target the test set up.
				ExpectError: regexp.MustCompile(`(?s)Error\s+Updating\s+MCP\s+Tunnel.*HTTP\s+400.*` + regexp.QuoteMeta(url)),
			},
			{
				// Nor can the tunnel be deleted out from under the assignment.
				PreConfig: func() {
					// The refused narrowing changed nothing in Obot.
					tunnel, err := testAccTunnelClient(t).GetTunnel(t.Context(), bID)
					if err != nil || !slices.Contains(tunnel.Manifest.AllowedURLs, url) {
						t.Fatalf("the refused update changed the tunnel (err = %v)", err)
					}
					err = testAccTunnelClient(t).DeleteTunnel(t.Context(), bID)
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

	imported := assignment + fmt.Sprintf(`import {
  to = %s
  id = %q
}
`, tunnelAssignmentAddress, "default|tunnel-tool|"+source)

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
				// An import block adopts the assignment during a normal apply. A
				// persisted ImportState step skips init, and OpenTofu 1.13 fails it
				// with "Inconsistent dependency lock file". The previous step shows
				// creating this assignment fails, so adopting the existing one is
				// the only way this step can succeed.
				Config: imported,
				// Adopting must leave the saved assignment as it is, not update it.
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(tunnelAssignmentAddress, plancheck.ResourceActionNoop),
				}},
				ConfigStateChecks: testAccTunnelAssignmentState(true, url),
			},
			{
				// Without the import block, an assignment missing from state plans a
				// create instead of passing as a fresh import.
				Config: assignment,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectEmptyPlan(),
				}},
				ConfigStateChecks: testAccTunnelAssignmentState(true, url),
			},
		},
	})
}
