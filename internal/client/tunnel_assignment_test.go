// SPDX-License-Identifier: MPL-2.0

package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestTunnelAssignmentFormattingRedactsURLs(t *testing.T) {
	const display = "https://inventory.example/mcp"
	input := TunnelAssignmentInput{
		TunnelID:    "mt1office",
		ExpectedURL: "https://user:fixture-password@inventory.example/mcp?token=fixture-token#fixture-fragment",
	}
	for _, value := range []any{
		TunnelAssignmentKey{CatalogID: "default", EntryKey: "inventory", SourceURL: display + "?token=fixture-token"},
		input,
		TunnelAssignment{TunnelAssignmentInput: input},
	} {
		for _, verb := range []string{"%+v", "%#v"} {
			got := fmt.Sprintf(verb, value)
			if !strings.Contains(got, display) || strings.Contains(got, "fixture-") {
				t.Errorf("%T did not format the URL safely with %s", value, verb)
			}
		}
	}
}

func TestTunnelAssignmentRedactsReportedURLs(t *testing.T) {
	const source = "https://github.example/catalog?ref=https&other=do-not-print&private_token=fixture%2Ftoken"
	const target = "HtTpS://warehouse.example/mcp?token=mixed-case-credential"
	reason := "allowlist excludes https://op's:username-secret@inventory.example/mcp and " + target +
		" and ssh://git:password'ssh-secret@git.example/catalog" +
		" and https://user:scheme-secret@routing.example/mcp?token=scheme-query from " + source + " or " + url.QueryEscape(source) +
		" (credential fixture/token or fixture%2Ftoken)"
	input := TunnelAssignmentInput{TunnelID: "mt1office", ExpectedURL: "https://warehouse.example/mcp"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sourceURL") != source {
			t.Error("request did not preserve the configured source URL")
		}
		if r.Method == http.MethodPut {
			http.Error(w, reason, http.StatusBadRequest)
			return
		}
		if err := json.NewEncoder(w).Encode(TunnelAssignment{TunnelAssignmentInput: input, Reason: reason}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	conn, err := New(server.URL, "test-key", "test")
	if err != nil {
		t.Fatal(err)
	}
	key := TunnelAssignmentKey{
		CatalogID: "default",
		SourceURL: source,
		EntryKey:  "inventory.v1",
	}
	_, putErr := conn.PutTunnelAssignment(t.Context(), key, input)
	if putErr == nil {
		t.Fatal("expected an assignment API error")
	}
	saved, err := conn.GetTunnelAssignment(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	for label, message := range map[string]string{"API error": putErr.Error(), "refresh reason": saved.Reason} {
		for _, location := range []string{"inventory.example/mcp", "warehouse.example/mcp", "ssh://git.example/catalog", "routing.example/mcp"} {
			if !strings.Contains(message, location) {
				t.Errorf("%s did not include the sanitized location %s", label, location)
			}
		}
		for _, secret := range []string{"do-not-print", "fixture/token", "fixture%2Ftoken", "fixture%252Ftoken",
			"username-secret", "ssh-secret", "scheme-secret", "scheme-query", "mixed-case-credential"} {
			if strings.Contains(message, secret) {
				t.Errorf("%s included a URL credential or query value", label)
			}
		}
	}
	for _, raw := range []string{target, "https://warehouse.example/mcp#section", "https://warehouse.example/mcp#"} {
		if ValidAssignmentURL(raw) {
			t.Fatal("accepted a destination URL with a query or fragment")
		}
	}
}

func TestTunnelAssignmentPutReportsMissingReadBack(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			http.Error(w, "write failed", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	conn, err := New(server.URL, "test-key", "test")
	if err != nil {
		t.Fatal(err)
	}
	saved, err := conn.PutTunnelAssignment(t.Context(), TunnelAssignmentKey{
		CatalogID: "default", SourceURL: "https://github.example/catalog", EntryKey: "inventory",
	}, TunnelAssignmentInput{TunnelID: "mt1office", ExpectedURL: "https://warehouse.example/mcp"})
	if saved != nil || err == nil || !strings.Contains(err.Error(), "no assignment was found on read-back") || !strings.Contains(err.Error(), "write failed") {
		t.Fatalf("expected the original write failure and a missing read-back, got %v", err)
	}
}

func TestTunnelAssignmentRedactsQuotedDestinationCredentials(t *testing.T) {
	const expected = `https://inventory.example/mcp?token="expected-secret"`
	const current = `https://warehouse.example/mcp?token="current-secret"`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		response := TunnelAssignment{
			TunnelAssignmentInput: TunnelAssignmentInput{TunnelID: "mt1office", ExpectedURL: expected},
			CurrentURL:            current,
			Reason:                fmt.Sprintf("allowlist excludes %s and %q (credentials expected-secret and current-secret)", expected, current),
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	conn, err := New(server.URL, "test-key", "test")
	if err != nil {
		t.Fatal(err)
	}
	saved, err := conn.GetTunnelAssignment(t.Context(), TunnelAssignmentKey{
		CatalogID: "default", SourceURL: "https://github.example/catalog", EntryKey: "inventory",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(saved.Reason, "allowlist excludes") || strings.Contains(saved.Reason, "-secret") {
		t.Fatal("refresh reason did not redact quoted and standalone destination credentials")
	}
}

func TestTunnelAssignmentOmitsHTTPErrorWithQuotedQuery(t *testing.T) {
	const destination = `https://inventory.example/mcp?token="fixture-secret"`
	const source = "https://github.example/catalog"
	for _, message := range []string{
		"allowlist excludes " + destination,
		fmt.Sprintf("allowlist excludes %q", destination),
	} {
		t.Run(fmt.Sprintf("escaped=%t", strings.Contains(message, `\"`)), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, message, http.StatusBadRequest)
			}))
			defer server.Close()
			conn, err := New(server.URL, "test-key", "test")
			if err != nil {
				t.Fatal(err)
			}
			_, err = conn.GetTunnelAssignment(t.Context(), TunnelAssignmentKey{
				CatalogID: "default", SourceURL: source, EntryKey: "inventory",
			})
			var failure *HTTPError
			if !errors.As(err, &failure) || failure.StatusCode != http.StatusBadRequest || failure.Message != "" {
				t.Fatal("expected the HTTP status without the error body containing a quoted query value")
			}
		})
	}
}

func TestTunnelAssignmentOmitsTruncatedHTTPError(t *testing.T) {
	const partialURL = "https://fixture-userinfo"
	prefix := strings.Repeat("err ", maxErrorMessageBytes)[:maxErrorMessageBytes-len(partialURL)-1] + " "
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, prefix+partialURL+"@inventory.example/mcp", http.StatusBadRequest)
	}))
	defer server.Close()
	conn, err := New(server.URL, "test-key", "test")
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.GetTunnelAssignment(t.Context(), TunnelAssignmentKey{
		CatalogID: "default", SourceURL: "https://github.example/catalog", EntryKey: "inventory",
	})
	var failure *HTTPError
	if !errors.As(err, &failure) || failure.StatusCode != http.StatusBadRequest || failure.Message != "" {
		t.Fatal("expected the HTTP status without the truncated error body")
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
