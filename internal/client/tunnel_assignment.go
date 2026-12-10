// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// TunnelAssignmentKey identifies an entry within its configured Git source.
// The entry's Obot object ID can change independently of this key.
type TunnelAssignmentKey struct {
	CatalogID string
	SourceURL string
	EntryKey  string
}

// String formats the key without exposing credentials in the source URL.
func (k TunnelAssignmentKey) String() string {
	return fmt.Sprintf("tunnel assignment key (%s, %s, %s)", k.CatalogID, k.EntryKey, DisplaySourceURL(k.SourceURL))
}

// GoString also redacts the source URL in %#v formatting.
func (k TunnelAssignmentKey) GoString() string { return k.String() }

// ValidCatalogEntryKey matches the DNS-style key in a Git catalog manifest.
func ValidCatalogEntryKey(key string) bool {
	if len(key) > 253 {
		return false
	}
	for label := range strings.SplitSeq(key, ".") {
		if !ValidObjectID(label) {
			return false
		}
	}
	return true
}

func (k TunnelAssignmentKey) endpoint() (string, error) {
	path, err := catalogPath(k.CatalogID)
	if err != nil {
		return "", err
	}
	if !ValidCatalogEntryKey(k.EntryKey) {
		return "", fmt.Errorf("invalid Git catalog entry key")
	}
	u, err := url.Parse(k.SourceURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.TrimSpace(k.SourceURL) != k.SourceURL {
		return "", fmt.Errorf("source URL must be an exact HTTPS catalog source URL without embedded credentials")
	}
	query := url.Values{"sourceURL": {k.SourceURL}}
	return path + "/entries/by-key/" + k.EntryKey + "/tunnel?" + query.Encode(), nil
}

// TunnelAssignmentInput is the approval stored on a Git-synced entry.
type TunnelAssignmentInput struct {
	TunnelID    string `json:"tunnelName"`
	ExpectedURL string `json:"expectedURL"`
}

// String formats the approval without exposing credentials in a URL returned by Obot.
func (a TunnelAssignmentInput) String() string {
	return fmt.Sprintf("tunnel assignment (%s, %s)", a.TunnelID, DisplaySourceURL(a.ExpectedURL))
}

// GoString also redacts the approved URL in %#v formatting.
func (a TunnelAssignmentInput) GoString() string { return a.String() }

// TunnelAssignment includes the approval and the server's validation result.
// It inherits the approval's redacting formatters.
type TunnelAssignment struct {
	TunnelAssignmentInput
	CurrentURL string `json:"currentURL"`
	Valid      bool   `json:"valid"`
	Reason     string `json:"reason,omitempty"`
}

// ValidAssignmentURL accepts a literal remote destination safe for Terraform state.
func ValidAssignmentURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") &&
		u.Hostname() != "" && u.User == nil && u.RawQuery == "" && strings.TrimSpace(raw) == raw &&
		!strings.Contains(raw, "${") && !strings.Contains(raw, "#")
}

// Apostrophes can appear in URL userinfo.
var assignmentMessageURL = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"<>]+`)

// A double quote after the query starts can leave part of the value outside the URL match.
var assignmentQuotedQuery = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"<>?#]+\?[^\s"<>]*(?:=\s*)?"`)

func (c *Client) assignmentDiagnostic(message string, urls ...string) string {
	var credentialURLs, credentials []string
	for _, raw := range urls {
		_, secrets := StripURLCredentials(raw)
		if len(secrets) == 0 {
			continue
		}
		credentialURLs = append(credentialURLs, raw)
		credentials = append(credentials, secrets...)
		for _, secret := range secrets {
			if unquoted, err := strconv.Unquote(secret); err == nil && unquoted != "" {
				credentials = append(credentials, unquoted)
			}
		}
	}
	// A quoted query value can extend beyond the URL matcher.
	message = redactAssignmentValues(message, credentialURLs)
	// A source query value can overlap URL syntax, so sanitize URLs before replacing standalone credentials.
	message = assignmentMessageURL.ReplaceAllStringFunc(message, DisplaySourceURL)
	return c.Redact(redactAssignmentValues(message, credentials))
}

func redactAssignmentValues(message string, values []string) string {
	if len(values) == 0 {
		return message
	}
	var candidates []string
	for _, value := range values {
		quoted := strconv.Quote(value)
		candidates = append(candidates, value, url.QueryEscape(value), url.PathEscape(value), quoted[1:len(quoted)-1])
	}
	slices.SortFunc(candidates, func(a, b string) int { return len(b) - len(a) })
	var replacements []string
	for _, value := range candidates {
		replacements = append(replacements, value, "[REDACTED]")
	}
	return strings.NewReplacer(replacements...).Replace(message)
}

func (c *Client) requestTunnelAssignment(ctx context.Context, key TunnelAssignmentKey, method, body string, result any) error {
	endpoint, err := key.endpoint()
	if err != nil {
		return err
	}
	if err := c.request(ctx, method, endpoint, body, result); err != nil {
		path, _, _ := strings.Cut(endpoint, "?")
		var failure *HTTPError
		if errors.As(err, &failure) {
			safe := *failure
			safe.Path = path
			if safe.messageIncomplete || assignmentQuotedQuery.MatchString(safe.Message) {
				// A truncated or ambiguously quoted URL can expose credentials after sanitization.
				safe.Message = ""
			} else {
				safe.Message = c.assignmentDiagnostic(safe.Message, key.SourceURL)
			}
			return &safe
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var transport *url.Error
		if errors.As(err, &transport) {
			return fmt.Errorf("connecting to Obot tunnel assignment API: %s", c.assignmentDiagnostic(transport.Err.Error(), key.SourceURL))
		}
		return errors.New(c.assignmentDiagnostic(strings.ReplaceAll(err.Error(), endpoint, path), key.SourceURL))
	}
	return nil
}

func (c *Client) GetTunnelAssignment(ctx context.Context, key TunnelAssignmentKey) (*TunnelAssignment, error) {
	var result TunnelAssignment
	if err := c.requestTunnelAssignment(ctx, key, http.MethodGet, "", &result); err != nil {
		return nil, err
	}
	return c.sanitizeTunnelAssignment(&result, key.SourceURL), nil
}

func (c *Client) sanitizeTunnelAssignment(result *TunnelAssignment, sourceURL string) *TunnelAssignment {
	result.Reason = c.assignmentDiagnostic(result.Reason, sourceURL, result.ExpectedURL, result.CurrentURL)
	if result.CurrentURL != "" {
		result.CurrentURL = DisplaySourceURL(result.CurrentURL)
	}
	return result
}

// PutTunnelAssignment returns a result alongside an error only when Obot confirmed the requested approval was saved.
func (c *Client) PutTunnelAssignment(ctx context.Context, key TunnelAssignmentKey, input TunnelAssignmentInput) (*TunnelAssignment, error) {
	if !ValidTunnelID(input.TunnelID) || !ValidAssignmentURL(input.ExpectedURL) {
		return nil, fmt.Errorf("tunnel assignment requires a tunnel ID and a literal HTTP or HTTPS URL without userinfo, query, or fragment")
	}
	body, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	var result TunnelAssignment
	if err := c.requestTunnelAssignment(ctx, key, http.MethodPut, string(body), &result); err != nil {
		var failure *HTTPError
		if ctx.Err() != nil || (errors.As(err, &failure) && failure.StatusCode < http.StatusInternalServerError) {
			return nil, err
		}
		// Obot saves before requesting catalog sync, and an identical PUT requests sync again.
		saved, readErr := c.GetTunnelAssignment(ctx, key)
		if IsNotFound(readErr) {
			return nil, fmt.Errorf("no assignment was found on read-back: %w", err)
		}
		if readErr != nil {
			return nil, fmt.Errorf("assignment may have been saved, but read-back failed (%v): %w", readErr, err)
		}
		if saved.TunnelAssignmentInput != input {
			return nil, err
		}
		result = TunnelAssignment{}
		if retryErr := c.requestTunnelAssignment(ctx, key, http.MethodPut, string(body), &result); retryErr != nil {
			return saved, fmt.Errorf("assignment was observed saved, but catalog sync could not be confirmed: %w", retryErr)
		}
	}
	if result.TunnelAssignmentInput != input {
		saved, readErr := c.GetTunnelAssignment(ctx, key)
		if IsNotFound(readErr) {
			return nil, fmt.Errorf("the Obot write response did not confirm the requested approval and no assignment was found on read-back")
		}
		if readErr == nil && saved.TunnelAssignmentInput == input {
			return saved, fmt.Errorf("the assignment was saved but Obot returned a different approval in the write response")
		}
		return nil, fmt.Errorf("the requested tunnel assignment was not confirmed and may have been saved")
	}
	if !result.Valid || result.CurrentURL != input.ExpectedURL {
		result.Valid = false
		return c.sanitizeTunnelAssignment(&result, key.SourceURL), fmt.Errorf("the assignment was saved but Obot did not confirm it was valid for the requested URL")
	}
	return c.sanitizeTunnelAssignment(&result, key.SourceURL), nil
}

func (c *Client) DeleteTunnelAssignment(ctx context.Context, key TunnelAssignmentKey) error {
	err := c.requestTunnelAssignment(ctx, key, http.MethodDelete, "", nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}
