package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/gin-gonic/gin"
	qoderauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/qoder"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

var qoderCampaignTransportFactory = func(h *Handler, auth *coreauth.Auth) (http.RoundTripper, bool) {
	return h.apiCallTransportWithMode(auth)
}

const (
	qoderCampaignsPath = "/sash/api/v1/me/campaigns"
	qoderClaimPathFmt  = "/sash/api/v1/me/campaigns/%s/claim"
	qoderDesktopVer    = "0.4.8"
)

// GetQoderCampaigns lists the Qoder daily-reward campaigns for one credential.
//
// Endpoint: GET /v0/management/qoder-campaigns?auth_index=<index>
func (h *Handler) GetQoderCampaigns(c *gin.Context) {
	auth := h.findQoderAuth(strings.TrimSpace(c.Query("auth_index")))
	if auth == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no qoder credential found"})
		return
	}
	result, err := h.qoderCampaigns(c.Request.Context(), auth)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "qoder campaigns request failed: " + err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"auth_index": auth.Index,
		"auth_name":  auth.FileName,
		"campaigns":  result,
	})
}

// PostQoderCheckin claims all currently claimable Qoder campaigns.
//
// Endpoint: POST /v0/management/qoder-checkin
func (h *Handler) PostQoderCheckin(c *gin.Context) {
	auth := h.findQoderAuth(strings.TrimSpace(c.Query("auth_index")))
	if auth == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no qoder credential found"})
		return
	}
	ctx := c.Request.Context()
	list, err := h.qoderCampaigns(ctx, auth)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "qoder campaigns request failed: " + err.Error()})
		return
	}
	claimed := make([]map[string]any, 0)
	for _, item := range list {
		status := strings.ToUpper(strings.TrimSpace(anyToStringValue(item["claim_status"])))
		if status != "CLAIMABLE" {
			continue
		}
		id := strings.TrimSpace(anyToStringValue(item["campaign_id"]))
		if id == "" {
			continue
		}
		outcome, errClaim := h.qoderClaimCampaign(ctx, auth, id)
		if errClaim != nil {
			claimed = append(claimed, map[string]any{"campaign_id": id, "ok": false, "error": errClaim.Error()})
			continue
		}
		claimed = append(claimed, outcome)
	}
	c.JSON(http.StatusOK, gin.H{
		"auth_index": auth.Index,
		"auth_name":  auth.FileName,
		"campaigns":  list,
		"results":    claimed,
	})
}

func (h *Handler) findQoderAuth(authIndex string) *coreauth.Auth {
	if h == nil || h.authManager == nil {
		return nil
	}
	if authIndex != "" {
		if auth, ok := h.authManager.GetByIndex(authIndex); ok && auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "qoder") {
			return auth
		}
		return nil
	}
	auths := h.authManager.List()
	candidates := make([]*coreauth.Auth, 0, len(auths))
	for _, auth := range auths {
		if auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "qoder") {
			candidates = append(candidates, auth)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		left := candidates[i]
		right := candidates[j]
		if !left.CreatedAt.Equal(right.CreatedAt) {
			return left.CreatedAt.Before(right.CreatedAt)
		}
		return left.ID < right.ID
	})
	return candidates[0]
}

func (h *Handler) qoderDesktopHeaders(ctx context.Context, auth *coreauth.Auth) (http.Header, error) {
	token, err := h.resolveTokenForAuth(ctx, auth)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("qoder access token not found")
	}
	uid := ""
	if auth.Metadata != nil {
		if v, ok := auth.Metadata["uid"].(string); ok {
			uid = strings.TrimSpace(v)
		}
	}
	headers := http.Header{}
	headers.Set("Accept", "application/json")
	headers.Set("User-Agent", "Qoder")
	headers.Set("Authorization", "Bearer "+token)
	headers.Set("Cosy-Clienttype", "10")
	headers.Set("Cosy-Version", qoderDesktopVer)
	if uid != "" {
		headers.Set("Cosy-Machineos", qoderauth.QoderMachineOS())
		headers.Set("Cosy-Machinehostname", qoderauth.DeriveQoderHostname(uid))
	}
	return headers, nil
}

func (h *Handler) qoderCampaignHTTPClient(auth *coreauth.Auth, targetURL *url.URL) *http.Client {
	resolver := h.apiCallDNSResolver()
	transport, proxied := qoderCampaignTransportFactory(h, auth)
	return &http.Client{
		Timeout:       0,
		CheckRedirect: newAPICallRedirectPolicy(targetURL, true, resolver),
		Transport:     newSecuredAPICallTransport(transport, resolver, proxied),
	}
}

func (h *Handler) qoderCampaigns(ctx context.Context, auth *coreauth.Auth) ([]map[string]any, error) {
	headers, err := h.qoderDesktopHeaders(ctx, auth)
	if err != nil {
		return nil, err
	}
	base, errBase := h.qoderOpenAPIBaseForAuth(ctx, auth)
	if errBase != nil {
		return nil, errBase
	}
	targetURL := base + qoderCampaignsPath
	body, err := h.qoderHTTPGet(ctx, auth, targetURL, headers)
	if err != nil {
		return nil, err
	}
	root := gjson.ParseBytes(body)
	return normalizeQoderCampaigns(root), nil
}

func (h *Handler) qoderClaimCampaign(ctx context.Context, auth *coreauth.Auth, campaignID string) (map[string]any, error) {
	campaignID = strings.TrimSpace(campaignID)
	if campaignID == "" {
		return nil, errors.New("campaign id is empty")
	}
	headers, err := h.qoderDesktopHeaders(ctx, auth)
	if err != nil {
		return nil, err
	}
	base, errBase := h.qoderOpenAPIBaseForAuth(ctx, auth)
	if errBase != nil {
		return nil, errBase
	}
	headers.Set("Content-Type", "application/json")
	targetURL := base + fmt.Sprintf(qoderClaimPathFmt, url.PathEscape(campaignID))
	parsedURL, errParse := url.Parse(targetURL)
	if errParse != nil {
		return nil, errParse
	}
	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader([]byte("{}")))
	if errReq != nil {
		return nil, errReq
	}
	req.Header = headers
	client := h.qoderCampaignHTTPClient(auth, parsedURL)
	resp, errDo := client.Do(req)
	if errDo != nil {
		return nil, errDo
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("qoder claims: close response body error: %v", errClose)
		}
	}()
	raw, errRead := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if errRead != nil {
		return nil, errRead
	}
	root := gjson.ParseBytes(raw)
	out := map[string]any{
		"campaign_id":  campaignID,
		"ok":           resp.StatusCode >= 200 && resp.StatusCode < 300,
		"http_status":  resp.StatusCode,
		"status":       root.Get("status").String(),
		"replayed":     root.Get("replayed").Bool(),
		"failure_code": root.Get("failureCode").String(),
	}
	if !out["ok"].(bool) {
		out["error"] = strings.TrimSpace(string(raw))
	}
	return out, nil
}

func (h *Handler) qoderHTTPGet(ctx context.Context, auth *coreauth.Auth, targetURL string, headers http.Header) ([]byte, error) {
	parsedURL, errParse := url.Parse(targetURL)
	if errParse != nil {
		return nil, errParse
	}
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if errReq != nil {
		return nil, errReq
	}
	req.Header = headers
	client := h.qoderCampaignHTTPClient(auth, parsedURL)
	resp, errDo := client.Do(req)
	if errDo != nil {
		return nil, errDo
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("qoder campaigns: close response body error: %v", errClose)
		}
	}()
	raw, errRead := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if errRead != nil {
		return nil, errRead
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &qoderHTTPStatusError{status: resp.StatusCode, body: strings.TrimSpace(string(raw))}
	}
	return raw, nil
}

type qoderHTTPStatusError struct {
	status int
	body   string
}

func (e *qoderHTTPStatusError) Error() string {
	return "status " + httpStatusText(e.status) + ": " + e.body
}

func httpStatusText(code int) string {
	return http.StatusText(code)
}

func (h *Handler) qoderOpenAPIBaseForAuth(ctx context.Context, auth *coreauth.Auth) (string, error) {
	base := qoderauth.OpenAPIBase
	if auth != nil && auth.Metadata != nil {
		if v, ok := auth.Metadata["base_url"].(string); ok && strings.TrimSpace(v) != "" {
			base = strings.TrimRight(strings.TrimSpace(v), "/")
		}
	}
	parsed, errParse := url.Parse(base)
	if errParse != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("invalid qoder base_url")
	}
	if errValidate := validateAPICallURL(ctx, parsed, h.apiCallDNSResolver()); errValidate != nil {
		return "", fmt.Errorf("qoder base_url not allowed: %w", errValidate)
	}
	return base, nil
}

func normalizeQoderCampaigns(root gjson.Result) []map[string]any {
	out := []map[string]any{}
	raw := root.Get("campaigns")
	if !raw.Exists() || !raw.IsArray() {
		return out
	}
	raw.ForEach(func(_, item gjson.Result) bool {
		if !item.IsObject() {
			return true
		}
		entry := map[string]any{
			"campaign_id":        strings.TrimSpace(firstNonEmptyCampaignField(item, "campaignId", "campaign_id")),
			"campaign_key":       strings.TrimSpace(firstNonEmptyCampaignField(item, "campaignKey", "campaign_key")),
			"action_type":        strings.TrimSpace(firstNonEmptyCampaignField(item, "actionType", "action_type")),
			"claim_status":       strings.TrimSpace(firstNonEmptyCampaignField(item, "claimStatus", "claim_status")),
			"unavailable_reason": strings.TrimSpace(firstNonEmptyCampaignField(item, "unavailableReason", "unavailable_reason")),
			"title":              "",
			"description":        "",
		}
		placements := item.Get("placements")
		if placements.Exists() && placements.IsArray() {
			placements.ForEach(func(_, pl gjson.Result) bool {
				content := pl.Get("content")
				if !content.Exists() {
					return true
				}
				if entry["title"] == "" {
					entry["title"] = strings.TrimSpace(firstNonEmptyCampaignField(content, "zh.title", "en.title"))
				}
				if entry["description"] == "" {
					entry["description"] = strings.TrimSpace(firstNonEmptyCampaignField(content, "zh.description", "en.description"))
				}
				return entry["title"] == "" || entry["description"] == ""
			})
		}
		if benefit := item.Get("benefit"); benefit.Exists() {
			entry["benefit_kind"] = benefit.Get("kind").String()
			entry["benefit_amount"] = benefit.Get("amount").Int()
		}
		out = append(out, entry)
		return true
	})
	return out
}

func firstNonEmptyCampaignField(value gjson.Result, paths ...string) string {
	for _, path := range paths {
		if v := value.Get(path); v.Exists() && strings.TrimSpace(v.String()) != "" {
			return v.String()
		}
	}
	return ""
}

func anyToStringValue(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case nil:
		return ""
	default:
		return strings.TrimSpace(jsonString(v))
	}
}

func jsonString(value any) string {
	data, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		return ""
	}
	return string(data)
}
