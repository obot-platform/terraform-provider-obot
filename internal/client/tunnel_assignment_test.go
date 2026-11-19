// SPDX-License-Identifier: MPL-2.0

package client

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTunnelAssignmentRedactsErrorURLs(t *testing.T) {
	const source = "https://github.example/catalog?ref=do-not-print"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sourceURL") != source {
			t.Error("request did not preserve the configured source URL")
		}
		http.Error(w, "allowlist excludes https://user:secret@inventory.example/mcp?token=private", http.StatusBadRequest)
	}))
	defer server.Close()
	conn, err := New(server.URL, "test-key", "test")
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.GetTunnelAssignment(t.Context(), TunnelAssignmentKey{
		CatalogID: "default",
		SourceURL: source,
		EntryKey:  "inventory.v1",
	})
	if err == nil || !strings.Contains(err.Error(), "https://inventory.example/mcp") {
		t.Fatalf("expected sanitized API error, got %v", err)
	}
	for _, secret := range []string{"do-not-print", "secret", "token=private"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatal("assignment error included a URL credential or query value")
		}
	}
}

func TestTunnelAssignmentKeyValidation(t *testing.T) {
	for _, key := range []string{"", "a/b", ".a", "..", "a..b", "a?b", "a%2Fb"} {
		if ValidCatalogEntryKey(key) {
			t.Errorf("accepted invalid entry key %q", key)
		}
	}
	for _, key := range []string{"inventory", "inventory-1.v2"} {
		if !ValidCatalogEntryKey(key) {
			t.Errorf("rejected valid entry key %q", key)
		}
	}
}
