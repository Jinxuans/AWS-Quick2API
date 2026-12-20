package quick

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/clientversion"
	"quick2api/internal/netguard"
	"quick2api/internal/netproxy"
)

// gatewayWSPath is the enterprise AIDP Gateway's conversation WebSocket path.
const gatewayWSPath = "/ws/service/SpaceNeedleConversationService/operation/ChatBidirectionalStream"

// gatewayHostEntry caches the cell host and WebSocket path returned by
// GET /v1/discovery for one tenant.
type gatewayHostEntry struct {
	host    string
	path    string
	expires time.Time
}

func gatewayAccountID(acct auth.Account) (string, error) {
	id := strings.TrimSpace(acct.AWSAccountID)
	if id == "" {
		return "", fmt.Errorf("gateway account %s has no aws_account_id", acct.ID)
	}
	return id, nil
}

// gatewayWSHost resolves the tenant's conversation cell host and WebSocket
// path from GET /v1/discovery. It falls back to the tenant host when
// discovery fails, and caches successful answers per tenant.
func (m *Manager) gatewayWSHost(ctx context.Context, acct auth.Account) (string, string) {
	tenant := strings.TrimRight(acct.TenantURL, "/")
	fallbackHost := ""
	if u, err := url.Parse(tenant); err == nil {
		fallbackHost = u.Host
	}
	now := time.Now()
	m.gwMu.Lock()
	if entry, ok := m.gwHosts[tenant]; ok && now.Before(entry.expires) {
		m.gwMu.Unlock()
		return entry.host, entry.path
	}
	m.gwMu.Unlock()

	host, path := fallbackHost, gatewayWSPath
	fresh := false
	raw, err := m.gatewayREST(ctx, acct, http.MethodGet, "/v1/discovery", nil, nil)
	if err == nil {
		var disc struct {
			CellHost string `json:"cellHost"`
			WSPath   string `json:"wsPath"`
		}
		if json.Unmarshal(raw, &disc) == nil && strings.TrimSpace(disc.CellHost) != "" {
			if cell, herr := netguard.EnterpriseGatewayHost(disc.CellHost); herr == nil {
				host = cell
				fresh = true
				if p := strings.TrimSpace(disc.WSPath); strings.HasPrefix(p, "/") && !strings.Contains(p, "://") && !strings.ContainsAny(p, "?#") {
					path = p
				}
			}
		}
	}
	ttl := 30 * time.Second
	if fresh {
		ttl = 10 * time.Minute
	}
	if host != "" {
		m.gwMu.Lock()
		if m.gwHosts == nil {
			m.gwHosts = make(map[string]gatewayHostEntry)
		}
		m.gwHosts[tenant] = gatewayHostEntry{host: host, path: path, expires: now.Add(ttl)}
		m.gwMu.Unlock()
	}
	return host, path
}

// gatewayREST performs one authenticated REST call against the enterprise
// gateway: discovery, outposts and identity. The gateway RPC tunnel is
// separate (gatewayRPCEnvelope).
func (m *Manager) gatewayREST(ctx context.Context, acct auth.Account, method, path string, query url.Values, body any) (json.RawMessage, error) {
	effProxy := m.effectiveProxy(acct)
	client, err := m.httpClientForProxy(effProxy)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(strings.TrimSpace(acct.TenantURL), "/") + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	var reader io.Reader
	contentType := ""
	if body != nil {
		encoded, err := MarshalAIDPInner(body)
		if err != nil {
			return nil, err
		}
		reader = strings.NewReader(string(encoded))
		contentType = "application/json"
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, err
	}
	setQuickHeaders(req, acct, contentType)
	resp, err := client.Do(req)
	if err != nil {
		return nil, networkFailure(netproxy.SanitizeError(err, effProxy))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxAPIResponseBytes {
		return nil, fmt.Errorf("gateway %s %s response exceeds %d bytes", method, path, maxAPIResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := httpFailure(resp.StatusCode, "gateway "+method+" "+path+" failed")
		var refused *refusedError
		if errors.As(err, &refused) {
			refused.body = truncate(string(raw), maxRefusalText)
		}
		return nil, err
	}
	if len(raw) == 0 {
		return json.RawMessage("{}"), nil
	}
	if !json.Valid(raw) {
		return nil, fmt.Errorf("gateway %s %s returned a non-JSON body: %s", method, path, truncate(string(raw), 200))
	}
	return json.RawMessage(raw), nil
}

// gatewayRPCEnvelope calls one business route through the gateway's RPC
// tunnel:
//
//	POST /accounts/<account>/invocations/rpc?innerPath=<path>&_method=<METHOD>...
//
// The HTTP answer is a JSON string holding an api_response document. It is
// returned as that document so callers share operationStatus and sessionState
// with the social qbs-event tunnel.
func (m *Manager) gatewayRPCEnvelope(ctx context.Context, acct auth.Account, path, method string, query map[string]string, body any, outpostID, workingSessionID string) (json.RawMessage, error) {
	account, err := gatewayAccountID(acct)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("gateway rpc called with an empty path")
	}
	if method == "" {
		method = http.MethodPost
	}
	params := url.Values{}
	for key, value := range query {
		if key != "" && value != "" {
			params.Set(key, value)
		}
	}
	params.Set("innerPath", path)
	params.Set("_method", strings.ToUpper(method))
	if params.Get("surfaceType") == "" {
		params.Set("surfaceType", surfaceType)
	}
	if params.Get("appVersion") == "" {
		params.Set("appVersion", clientversion.Version)
	}
	if outpostID != "" {
		params.Set("outpostId", outpostID)
	}
	if workingSessionID != "" {
		params.Set("workingSessionId", workingSessionID)
	}
	endpoint := strings.TrimRight(strings.TrimSpace(acct.TenantURL), "/") +
		"/accounts/" + url.PathEscape(account) + "/invocations/rpc?" + params.Encode()
	if body == nil {
		body = map[string]any{}
	}
	encoded, err := MarshalAIDPInner(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(encoded)))
	if err != nil {
		return nil, err
	}
	setQuickHeaders(req, acct, "application/json")
	effProxy := m.effectiveProxy(acct)
	client, err := m.httpClientForProxy(effProxy)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, networkFailure(netproxy.SanitizeError(err, effProxy))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxAPIResponseBytes {
		return nil, fmt.Errorf("gateway %s response exceeds %d bytes", path, maxAPIResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := httpFailure(resp.StatusCode, "gateway "+path+" failed")
		var refused *refusedError
		if errors.As(err, &refused) {
			refused.body = truncate(string(raw), maxRefusalText)
		}
		return nil, err
	}
	inner := unquoteJSON(raw)
	if !json.Valid(inner) {
		return nil, fmt.Errorf("gateway %s returned invalid JSON: %s", path, truncate(string(raw), 200))
	}
	return json.RawMessage(inner), nil
}

// unwrapGatewayAPIResponse peels an api_response document returned by
// gatewayRPCEnvelope and returns its JSON body; non-2xx statuses become
// errors like unwrapAPIResponse does for the social tunnel.
func unwrapGatewayAPIResponse(path string, raw json.RawMessage) (json.RawMessage, error) {
	var api struct {
		Type   string          `json:"type"`
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(raw, &api); err != nil {
		return nil, fmt.Errorf("gateway %s returned invalid JSON: %w", path, err)
	}
	if api.Type != "api_response" {
		if !json.Valid(raw) {
			return nil, fmt.Errorf("gateway %s returned a non-JSON result", path)
		}
		return raw, nil
	}
	body := unquoteJSON(api.Body)
	if api.Status != 0 && (api.Status < 200 || api.Status >= 300) {
		if api.Status == http.StatusUnauthorized || api.Status == http.StatusForbidden {
			return nil, &AuthError{Status: api.Status, Msg: "gateway " + path + " rejected the token"}
		}
		return nil, fmt.Errorf("Quick %s failed (%d): %s", path, api.Status, truncate(string(body), 200))
	}
	if !json.Valid(body) {
		return nil, fmt.Errorf("Quick %s returned a non-JSON body: %s", path, truncate(string(body), 200))
	}
	return body, nil
}

// gatewayInvokeAgentQuery is invokeAgentQuery over the enterprise gateway RPC.
func (m *Manager) gatewayInvokeAgentQuery(ctx context.Context, acct auth.Account, method, path string, query map[string]string, body any) (json.RawMessage, error) {
	if body == nil {
		body = map[string]any{}
	}
	raw, err := m.gatewayRPCEnvelope(ctx, acct, path, method, query, body, stableOutpostID(acct), NewUUID())
	if err != nil {
		return nil, err
	}
	return unwrapGatewayAPIResponse(path, raw)
}

// gatewayQbsEvent maps qbsEvent operations onto the enterprise gateway's REST
// and RPC endpoints.
func (m *Manager) gatewayQbsEvent(ctx context.Context, acct auth.Account, kind string, body any) (json.RawMessage, error) {
	account, err := gatewayAccountID(acct)
	if err != nil {
		return nil, err
	}
	switch kind {
	case "invokeAgent":
		payload, ok := body.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("gateway invokeAgent needs an object, got %T", body)
		}
		path, _ := payload["path"].(string)
		if strings.TrimSpace(path) == "" {
			return nil, errors.New("gateway invokeAgent called with an empty path")
		}
		query := map[string]string{}
		switch qp := payload["queryParams"].(type) {
		case map[string]string:
			for k, v := range qp {
				query[k] = v
			}
		case map[string]any:
			for k, v := range qp {
				if s, ok := v.(string); ok {
					query[k] = s
				}
			}
		}
		method, _ := query["_method"]
		if method == "" {
			method = http.MethodPost
		}
		outpost, _ := payload["outpostId"].(string)
		working, _ := payload["workingSessionId"].(string)
		return m.gatewayRPCEnvelope(ctx, acct, path, method, query, payload["body"], outpost, working)

	case "putOutpost":
		payload, _ := body.(map[string]any)
		outpostID, _ := payload["outpostId"].(string)
		if outpostID == "" {
			return nil, errors.New("gateway putOutpost needs outpostId")
		}
		rest := map[string]any{
			"outpostId":    outpostID,
			"name":         payload["name"],
			"outpostType":  payload["outpostType"],
			"capabilities": payload["capabilities"],
		}
		raw, err := m.gatewayREST(ctx, acct, http.MethodPut, "/v1/accounts/"+url.PathEscape(account)+"/agents/outposts/"+url.PathEscape(outpostID), nil, rest)
		if err != nil {
			return nil, err
		}
		return raw, nil

	case "unregisterOutpost":
		payload, _ := body.(map[string]any)
		outpostID, _ := payload["outpostId"].(string)
		if outpostID == "" {
			return nil, errors.New("gateway unregisterOutpost needs outpostId")
		}
		_, err := m.gatewayREST(ctx, acct, http.MethodDelete, "/v1/accounts/"+url.PathEscape(account)+"/agents/outposts/"+url.PathEscape(outpostID), nil, nil)
		if err != nil {
			var refused *refusedError
			if errors.As(err, &refused) && refused.status == http.StatusNotFound {
				return json.RawMessage(`{"status":"ok"}`), nil
			}
			return nil, err
		}
		return json.RawMessage(`{"status":"ok"}`), nil

	case "listOutposts":
		payload, _ := body.(map[string]any)
		q := url.Values{}
		if v, ok := payload["maxResults"]; ok {
			q.Set("maxResults", fmt.Sprint(v))
		}
		if v, _ := payload["nextToken"].(string); v != "" {
			q.Set("nextToken", v)
		}
		return m.gatewayREST(ctx, acct, http.MethodGet, "/v1/accounts/"+url.PathEscape(account)+"/agents/outposts", q, nil)

	default:
		return nil, fmt.Errorf("gateway transport does not support %q", kind)
	}
}

// gatewayCurrentUser is the identity GET /identityservice/users/currentUser
// reports for an enterprise account.
type gatewayCurrentUser struct {
	Email        string
	DisplayName  string
	AWSAccountID string
	AccountName  string
	UserARN      string
	Edition      string
}

func (m *Manager) gatewayCurrentUser(ctx context.Context, acct auth.Account) (gatewayCurrentUser, error) {
	raw, err := m.gatewayREST(ctx, acct, http.MethodGet, "/identityservice/users/currentUser", nil, nil)
	if err != nil {
		return gatewayCurrentUser{}, err
	}
	var parsed struct {
		AccountName  string `json:"AccountName"`
		AwsAccountID string `json:"AwsAccountId"`
		Edition      string `json:"Edition"`
		User         struct {
			Arn         string `json:"Arn"`
			Email       string `json:"Email"`
			UserName    string `json:"UserName"`
			DisplayName string `json:"displayName"`
			FirstName   string `json:"firstName"`
			LastName    string `json:"lastName"`
		} `json:"User"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return gatewayCurrentUser{}, fmt.Errorf("gateway currentUser returned invalid JSON: %w", err)
	}
	clean := func(v string) string { return strings.Join(strings.Fields(v), " ") }
	out := gatewayCurrentUser{
		Email:        clean(parsed.User.Email),
		DisplayName:  clean(parsed.User.DisplayName),
		AWSAccountID: clean(parsed.AwsAccountID),
		AccountName:  clean(parsed.AccountName),
		UserARN:      clean(parsed.User.Arn),
		Edition:      clean(parsed.Edition),
	}
	if out.DisplayName == "" {
		out.DisplayName = clean(clean(parsed.User.FirstName) + " " + clean(parsed.User.LastName))
	}
	if out.DisplayName == "" {
		out.DisplayName = clean(parsed.User.UserName)
	}
	return out, nil
}

// fetchGatewayIdentity reads the enterprise account's identity from
// /identityservice/users/currentUser and records it on the stored account.
func (m *Manager) fetchGatewayIdentity(ctx context.Context, acct auth.Account) error {
	user, err := m.gatewayCurrentUser(ctx, acct)
	if err != nil {
		return err
	}
	if m.store != nil {
		if user.Email != "" || user.DisplayName != "" || user.AWSAccountID != "" {
			m.store.UpdateProfile(acct.ID, user.Email, user.DisplayName, user.AWSAccountID, "")
		}
		if user.Edition != "" {
			m.store.UpdateEdition(acct.ID, user.Edition)
		}
	}
	return nil
}

// fetchGatewayActor returns the enterprise user's ARN, from the account when
// it was captured at sign-in, or from currentUser.
func (m *Manager) fetchGatewayActor(ctx context.Context, acct auth.Account) (string, error) {
	if arn := strings.TrimSpace(acct.UserARN); arn != "" {
		return arn, nil
	}
	user, err := m.gatewayCurrentUser(ctx, acct)
	if err != nil {
		return "", err
	}
	if user.UserARN == "" {
		return "", errors.New("Quick cloud sign-in has no actor")
	}
	return user.UserARN, nil
}
