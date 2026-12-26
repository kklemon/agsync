package client

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/agsync/agsync/internal/api"
)

// HTTPClient communicates with agsync-server over HTTP(S).
type HTTPClient struct {
	baseURL string
	apiKey  string
	http    *http.Client
}

// NewHTTPClient creates an authenticated client for agsync-server.
func NewHTTPClient(serverURL, apiKey string) (*HTTPClient, error) {
	base := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if base == "" {
		return nil, errors.New("server URL is not configured (run `agsync login` or set AGSYNC_SERVER_URL)")
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, errors.New("API key is not configured (run `agsync login` or set AGSYNC_API_KEY)")
	}
	return &HTTPClient{
		baseURL: base,
		apiKey:  strings.TrimSpace(apiKey),
		http: &http.Client{
			Timeout: 120 * time.Second,
		},
	}, nil
}

func (c *HTTPClient) do(method, path string, body io.Reader, contentType string) (*http.Response, error) {
	req, err := http.NewRequest(method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return c.http.Do(req)
}

func decodeAPIError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	var errResp api.ErrorResponse
	if json.Unmarshal(raw, &errResp) == nil && errResp.Error != "" {
		return fmt.Errorf("server returned %d: %s", resp.StatusCode, errResp.Error)
	}
	msg := strings.TrimSpace(string(raw))
	if msg == "" {
		msg = resp.Status
	}
	return fmt.Errorf("server returned %d: %s", resp.StatusCode, msg)
}

// WhoAmI verifies the API key and returns the authenticated identity.
func (c *HTTPClient) WhoAmI() (*api.WhoAmIResponse, error) {
	resp, err := c.do(http.MethodGet, "/v1/whoami", nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(resp)
	}
	var out api.WhoAmIResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// PushRevision registers a revision and uploads its bundle blob if not already deduplicated on the server.
func (c *HTTPClient) PushRevision(ref, revID string, req api.PushRevisionRequest, blob []byte) (uploaded bool, err error) {
	body, err := json.Marshal(req)
	if err != nil {
		return false, err
	}
	resp, err := c.do(
		http.MethodPost,
		fmt.Sprintf("/v1/sessions/%s/revisions/%s", url.PathEscape(ref), url.PathEscape(revID)),
		bytes.NewReader(body),
		"application/json",
	)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, decodeAPIError(resp)
	}
	var pushResp api.PushRevisionResponse
	if err := json.NewDecoder(resp.Body).Decode(&pushResp); err != nil {
		return false, err
	}
	if !pushResp.UploadRequired {
		return false, nil
	}

	upResp, err := c.do(
		http.MethodPut,
		fmt.Sprintf("/v1/sessions/%s/revisions/%s/blob", url.PathEscape(ref), url.PathEscape(revID)),
		bytes.NewReader(blob),
		"application/octet-stream",
	)
	if err != nil {
		return false, err
	}
	defer upResp.Body.Close()
	if upResp.StatusCode != http.StatusOK {
		return false, decodeAPIError(upResp)
	}
	return true, nil
}

// Resolve queries the server for metadata on accessible session refs.
func (c *HTTPClient) Resolve(refs []api.ResolveRefQuery) ([]api.ResolvedSession, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(api.ResolveRequest{Refs: refs})
	if err != nil {
		return nil, err
	}
	resp, err := c.do(http.MethodPost, "/v1/sessions/resolve", bytes.NewReader(body), "application/json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(resp)
	}
	var out api.ResolveResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out.Sessions, nil
}

// ListSessions lists sessions accessible to the current user, optionally filtered by repo/agent.
func (c *HTTPClient) ListSessions(repoFingerprint, agent string) ([]api.ResolvedSession, error) {
	q := url.Values{}
	if repoFingerprint != "" {
		q.Set("repo", repoFingerprint)
	}
	if agent != "" {
		q.Set("agent", agent)
	}
	endpoint := "/v1/sessions"
	if encoded := q.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}
	resp, err := c.do(http.MethodGet, endpoint, nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(resp)
	}
	var out api.ListSessionsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out.Sessions, nil
}

// DownloadBlob fetches a session revision bundle and verifies its SHA-256 digest if expectedSHA256 is set.
func (c *HTTPClient) DownloadBlob(ref, revID, expectedSHA256 string) ([]byte, error) {
	if revID == "" {
		revID = "latest"
	}
	resp, err := c.do(
		http.MethodGet,
		fmt.Sprintf("/v1/sessions/%s/revisions/%s/blob", url.PathEscape(ref), url.PathEscape(revID)),
		nil,
		"",
	)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(resp)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if expectedSHA256 != "" {
		sum := sha256.Sum256(data)
		got := hex.EncodeToString(sum[:])
		if got != expectedSHA256 {
			return nil, fmt.Errorf("downloaded blob sha256 mismatch: expected %s, got %s", expectedSHA256, got)
		}
	}
	return data, nil
}

// ListGrants lists users granted access to ref.
func (c *HTTPClient) ListGrants(ref string) (*api.GrantsResponse, error) {
	resp, err := c.do(http.MethodGet, fmt.Sprintf("/v1/sessions/%s/grants", url.PathEscape(ref)), nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(resp)
	}
	var out api.GrantsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GrantAccess shares ref with username.
func (c *HTTPClient) GrantAccess(ref, username string) (*api.GrantsResponse, error) {
	body, _ := json.Marshal(api.GrantRequest{Username: username})
	resp, err := c.do(
		http.MethodPost,
		fmt.Sprintf("/v1/sessions/%s/grants", url.PathEscape(ref)),
		bytes.NewReader(body),
		"application/json",
	)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(resp)
	}
	var out api.GrantsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RevokeAccess removes username from ref's access list.
func (c *HTTPClient) RevokeAccess(ref, username string) (*api.GrantsResponse, error) {
	resp, err := c.do(
		http.MethodDelete,
		fmt.Sprintf("/v1/sessions/%s/grants/%s", url.PathEscape(ref), url.PathEscape(username)),
		nil,
		"",
	)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(resp)
	}
	var out api.GrantsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}
