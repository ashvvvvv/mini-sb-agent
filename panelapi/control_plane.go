package panelapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// ControlPlaneClient is the versioned agent-control API. It is separate from
// UniProxy so a native panel can evolve without inheriting Xboard's contract.
type ControlPlaneClient struct {
	BaseURL string
	Token   string
	AgentID string
	HTTP    minHTTPClient
}

type TopologyResponse struct {
	SchemaVersion int      `json:"schema_version"`
	Revision      string   `json:"revision"`
	Topology      Topology `json:"topology"`
}

type TrafficItem struct {
	NodeID   string `json:"node_id"`
	NodeType string `json:"node_type"`
	UserID   int    `json:"user_id"`
	Upload   int64  `json:"upload"`
	Download int64  `json:"download"`
}

type TrafficPushRequest struct {
	BatchID string        `json:"batch_id"`
	Items   []TrafficItem `json:"items"`
}

func NewControlPlaneClient(baseURL, token, agentID string) *ControlPlaneClient {
	return &ControlPlaneClient{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Token:   token,
		AgentID: agentID,
		HTTP:    minHTTPClient{Timeout: minHTTPTimeout},
	}
}

func (c *ControlPlaneClient) requestHeaders(extra map[string]string) (map[string]string, error) {
	if c.BaseURL == "" {
		return nil, fmt.Errorf("control plane base url is empty")
	}
	headers := make(map[string]string, len(extra)+2)
	for key, value := range extra {
		headers[key] = value
	}
	if c.Token != "" {
		headers["Authorization"] = "Bearer " + c.Token
	}
	if c.AgentID != "" {
		headers["X-Agent-ID"] = c.AgentID
	}
	return headers, nil
}

// FetchTopology returns changed=false for HTTP 304; callers retain their last
// verified topology. A response is rejected if its schema or topology is invalid.
func (c *ControlPlaneClient) FetchTopology(ctx context.Context, etag string) (TopologyResponse, bool, error) {
	headers, err := c.requestHeaders(nil)
	if err != nil {
		return TopologyResponse{}, false, err
	}
	if etag != "" {
		headers["If-None-Match"] = etag
	}
	resp, err := c.HTTP.do(ctx, "GET", c.BaseURL+"/api/v2/agent/topology", headers, nil)
	if err != nil {
		return TopologyResponse{}, false, err
	}
	if resp.StatusCode == 304 {
		return TopologyResponse{}, false, nil
	}
	if resp.StatusCode/100 != 2 {
		return TopologyResponse{}, false, fmt.Errorf("control plane topology status %d", resp.StatusCode)
	}
	var out TopologyResponse
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return TopologyResponse{}, false, err
	}
	if out.SchemaVersion != 1 {
		return TopologyResponse{}, false, fmt.Errorf("unsupported topology schema version %d", out.SchemaVersion)
	}
	if strings.TrimSpace(out.Revision) == "" {
		return TopologyResponse{}, false, fmt.Errorf("control plane topology revision is empty")
	}
	if err := out.Topology.Validate(); err != nil {
		return TopologyResponse{}, false, fmt.Errorf("invalid control plane topology: %w", err)
	}
	return out, true, nil
}

// PushTraffic is safe to retry only when BatchID remains stable. The panel must
// persist Idempotency-Key values before applying counters. Every item must
// carry its full node identity (node_id and node_type): the panel books usage
// per agent + node identity, so a bare node id is ambiguous.
func (c *ControlPlaneClient) PushTraffic(ctx context.Context, payload TrafficPushRequest) error {
	if strings.TrimSpace(payload.BatchID) == "" {
		return fmt.Errorf("traffic batch_id is empty")
	}
	if len(payload.Items) == 0 {
		return nil
	}
	for _, item := range payload.Items {
		if strings.TrimSpace(item.NodeID) == "" || strings.TrimSpace(item.NodeType) == "" {
			return fmt.Errorf("traffic item for user %d requires node_id and node_type", item.UserID)
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	headers, err := c.requestHeaders(map[string]string{
		"Content-Type":    "application/json",
		"Idempotency-Key": payload.BatchID,
	})
	if err != nil {
		return err
	}
	resp, err := c.HTTP.do(ctx, "POST", c.BaseURL+"/api/v2/agent/traffic", headers, body)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("control plane traffic status %d", resp.StatusCode)
	}
	return nil
}

type BootstrapRequest struct {
	BootstrapToken string `json:"bootstrap_token"`
	AgentUID       string `json:"agent_uid"`
	AgentType      string `json:"agent_type"`
}

type BootstrapResponse struct {
	AgentUID        string `json:"agent_uid"`
	Token           string `json:"token"`
	PanelGeneration string `json:"panel_generation"`
}

func (c *ControlPlaneClient) Bootstrap(ctx context.Context, in BootstrapRequest) (BootstrapResponse, error) {
	var out BootstrapResponse
	b, err := json.Marshal(in)
	if err != nil {
		return out, err
	}
	r, err := c.HTTP.do(ctx, "POST", c.BaseURL+"/api/v2/agent/bootstrap", map[string]string{"Content-Type": "application/json"}, b)
	if err != nil {
		return out, err
	}
	if r.StatusCode != 200 {
		return out, fmt.Errorf("bootstrap status %d", r.StatusCode)
	}
	if err = json.Unmarshal(r.Body, &out); err != nil {
		return out, err
	}
	if out.AgentUID != in.AgentUID || out.Token == "" || out.PanelGeneration == "" {
		return out, fmt.Errorf("invalid bootstrap response")
	}
	return out, nil
}

type SyncRequest struct {
	ETag                                   string
	AgentRev, AgentFailedRev               int64
	AgentFailedDigest, LedgerEpoch         string
	LedgerAckedSeq                         int64
	LedgerPayloadHash, LedgerSealedSummary string
	AgentCore, AgentCaps, AgentSSHPubKeys  string
}
type SyncMeta struct {
	ETag, PanelGeneration                                                      string
	ServerTime, LedgerCommittedSeq                                             int64
	LedgerCommittedHash, LedgerRecoveryStatus, LedgerMissingEpochs, RetryAfter string
}
type SyncResult struct {
	Meta        SyncMeta
	NotModified bool
	Body        SyncResponse
}

func decimal(n int64) string { return strconv.FormatInt(n, 10) }
func (c *ControlPlaneClient) Sync(ctx context.Context, q SyncRequest) (SyncResult, error) {
	var out SyncResult
	h := map[string]string{"Authorization": "Bearer " + c.Token, "X-Agent-Rev": decimal(q.AgentRev), "X-Ledger-Epoch": q.LedgerEpoch, "X-Ledger-Acked-Seq": decimal(q.LedgerAckedSeq), "X-Ledger-Payload-Hash": q.LedgerPayloadHash, "X-Ledger-Sealed-Summary": q.LedgerSealedSummary}
	if q.AgentFailedRev != 0 {
		h["X-Agent-Failed-Rev"] = decimal(q.AgentFailedRev)
		h["X-Agent-Failed-Digest"] = q.AgentFailedDigest
	}
	for k, v := range map[string]string{"If-None-Match": q.ETag, "X-Agent-Core": q.AgentCore, "X-Agent-Caps": q.AgentCaps, "X-Agent-SSH-PubKeys": q.AgentSSHPubKeys} {
		if v != "" {
			h[k] = v
		}
	}
	r, err := c.HTTP.do(ctx, "GET", c.BaseURL+"/api/v2/agent/sync", h, nil)
	if err != nil {
		return out, err
	}
	h = r.Headers
	out.Meta = SyncMeta{ETag: h["etag"], PanelGeneration: h["x-panel-generation"], LedgerCommittedHash: h["x-ledger-committed-hash"], LedgerRecoveryStatus: h["x-ledger-recovery-status"], LedgerMissingEpochs: h["x-ledger-missing-epochs"], RetryAfter: h["retry-after"]}
	for k, target := range map[string]*int64{"x-server-time": &out.Meta.ServerTime, "x-ledger-committed-seq": &out.Meta.LedgerCommittedSeq} {
		if h[k] != "" {
			*target, err = strconv.ParseInt(h[k], 10, 64)
			if err != nil || *target < 0 {
				return out, fmt.Errorf("invalid %s", k)
			}
		}
	}
	if (r.StatusCode == 200 || r.StatusCode == 304) && out.Meta.LedgerRecoveryStatus != "" && h["x-ledger-committed-seq"] == "" {
		return out, fmt.Errorf("missing ledger committed sequence")
	}
	switch r.StatusCode {
	case 304:
		out.NotModified = true
		return out, nil
	case 200:
		if err := json.Unmarshal(r.Body, &out.Body); err != nil {
			return out, err
		}
		return out, out.Body.Validate()
	default:
		return out, fmt.Errorf("sync status %d", r.StatusCode)
	}
}

type TrafficV2Payload struct {
	SchemaVersion   int             `json:"schema_version"`
	AgentUID        string          `json:"agent_uid"`
	Epoch           string          `json:"epoch"`
	Seq             int64           `json:"seq"`
	Mode            string          `json:"mode"`
	PanelGeneration string          `json:"panel_generation"`
	TopologyRev     int64           `json:"topology_rev"`
	Items           []TrafficV2Item `json:"items"`
}

type TrafficV2Item struct {
	ItemKey string `json:"item_key"`
	NodeID  int    `json:"node_id"`
	UserID  int    `json:"user_id"`
	U       int64  `json:"u"`
	D       int64  `json:"d"`
}

type TrafficV2Response struct {
	Applied          bool          `json:"applied"`
	Duplicate        bool          `json:"duplicate"`
	PanelGeneration  string        `json:"panel_generation"`
	BillingContextID string        `json:"billing_context_id"`
	Epoch            string        `json:"epoch"`
	Seq              int64         `json:"seq"`
	Result           TrafficResult `json:"result"`
}

type TrafficResult struct {
	AcceptedCount int            `json:"accepted_count"`
	AcceptedRawU  int64          `json:"accepted_raw_u"`
	AcceptedRawD  int64          `json:"accepted_raw_d"`
	Rejected      []RejectedItem `json:"rejected"`
}

type RejectedItem struct {
	ItemKey string `json:"item_key"`
	NodeID  int    `json:"node_id"`
	UserID  int    `json:"user_id"`
	Reason  string `json:"reason"`
}

type SeqRange struct {
	FromSeq int64 `json:"from_seq"`
	ToSeq   int64 `json:"to_seq"`
}

type RecoveryInflight struct {
	OldSeq      int64  `json:"old_seq"`
	PayloadHash string `json:"payload_hash"`
}

type TrafficRecoverRequest struct {
	RecoveryID          string            `json:"recovery_id"`
	PanelGeneration     string            `json:"panel_generation"`
	OldEpoch            string            `json:"old_epoch"`
	ExpectedSeq         int64             `json:"expected_seq"`
	UnrecoverableRanges []SeqRange        `json:"unrecoverable_ranges"`
	RecoverableSeqs     []int64           `json:"recoverable_seqs"`
	Inflight            *RecoveryInflight `json:"inflight"`
	NewEpoch            string            `json:"new_epoch"`
}

type TrafficRecoverResponse struct {
	RecoveryID      string `json:"recovery_id"`
	PanelGeneration string `json:"panel_generation"`
	NewEpoch        string `json:"new_epoch"`
}

func payloadHash(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
func FreezeTrafficV2Payload(p TrafficV2Payload) ([]byte, string, error) {
	if p.SchemaVersion == 0 {
		p.SchemaVersion = 2
	}
	if p.Mode == "" {
		p.Mode = "normal"
	}
	if p.SchemaVersion != 2 || p.Epoch == "" || p.Seq <= 0 || p.AgentUID == "" || len(p.Items) == 0 || (p.Mode != "normal" && p.Mode != "recovery_replay") {
		return nil, "", fmt.Errorf("invalid traffic payload")
	}
	p.Items = slices.Clone(p.Items)
	for i, it := range p.Items {
		if it.ItemKey == "" {
			p.Items[i].ItemKey = fmt.Sprintf("%d:%d", it.NodeID, it.UserID)
		}
	}
	slices.SortFunc(p.Items, func(a, b TrafficV2Item) int { return strings.Compare(a.ItemKey, b.ItemKey) })
	for i, it := range p.Items {
		if i > 0 && p.Items[i-1].ItemKey == it.ItemKey {
			return nil, "", fmt.Errorf("duplicate traffic item key")
		}
	}
	b, err := json.Marshal(p)
	if err != nil {
		return nil, "", err
	}
	return b, payloadHash(b), nil
}

type TrafficAPIError struct {
	StatusCode      int    `json:"-"`
	Code            string `json:"error"`
	EpochStatus     string `json:"epoch_status"`
	LastSeq         int64  `json:"last_seq"`
	ExpectedSeq     int64  `json:"expected_seq"`
	PanelGeneration string `json:"panel_generation"`
	Cause           error  `json:"-"`
}

func (e *TrafficAPIError) Error() string {
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return fmt.Sprintf("traffic status %d (%s)", e.StatusCode, e.Code)
}
func (e *TrafficAPIError) Unwrap() error { return e.Cause }
func (c *ControlPlaneClient) trafficPost(ctx context.Context, path, key string, b []byte, out any) error {
	h := map[string]string{"Content-Type": "application/json", "Authorization": "Bearer " + c.Token, "Idempotency-Key": key}
	r, err := c.HTTP.do(ctx, "POST", c.BaseURL+"/api/v2/agent/traffic"+path, h, b)
	if err != nil {
		return &TrafficAPIError{Code: "transient", Cause: err}
	}
	if r.StatusCode == 200 {
		if body := bytes.TrimSpace(r.Body); len(body) == 0 || body[0] != '{' {
			return &TrafficAPIError{Code: "transient", Cause: fmt.Errorf("missing traffic receipt")}
		}
		if err := json.Unmarshal(r.Body, out); err != nil {
			return &TrafficAPIError{Code: "transient", Cause: err}
		}
		return nil
	}
	e := &TrafficAPIError{StatusCode: r.StatusCode, Code: "transient"}
	switch r.StatusCode {
	case 400, 422:
		e.Code = "permanent_invalid"
	case 409:
		if json.Unmarshal(r.Body, e) != nil || (e.Code != "cursor_conflict" && e.Code != "seq_gap" && e.Code != "panel_generation_mismatch") {
			e.Code = "transient"
		}
	}
	return e
}
func (c *ControlPlaneClient) PushTrafficRaw(ctx context.Context, epoch string, seq int64, rawPayload []byte) (TrafficV2Response, error) {
	var out TrafficV2Response
	receipt := struct {
		*TrafficV2Response
		Result *TrafficResult `json:"result"`
	}{TrafficV2Response: &out}
	err := c.trafficPost(ctx, "", epoch+":"+decimal(seq), rawPayload, &receipt)
	if receipt.Result != nil {
		out.Result = *receipt.Result
	}
	if err == nil && (receipt.Result == nil || out.Epoch != epoch || out.Seq != seq || (!out.Applied && !out.Duplicate) || out.PanelGeneration == "") {
		err = &TrafficAPIError{Code: "transient", Cause: fmt.Errorf("invalid traffic receipt")}
	}
	return out, err
}
func (c *ControlPlaneClient) RecoverTraffic(ctx context.Context, in TrafficRecoverRequest) (TrafficRecoverResponse, error) {
	var out TrafficRecoverResponse
	b, err := json.Marshal(in)
	if err != nil {
		return out, err
	}
	err = c.trafficPost(ctx, "/recover", in.RecoveryID, b, &out)
	if err == nil {
		err = out.validate(in)
	}
	return out, err
}

func (r TrafficRecoverResponse) validate(in TrafficRecoverRequest) error {
	if r.RecoveryID != in.RecoveryID || r.NewEpoch != in.NewEpoch || r.PanelGeneration != "" && r.PanelGeneration != in.PanelGeneration {
		return &TrafficAPIError{Code: "transient", Cause: fmt.Errorf("mismatched recovery receipt")}
	}
	return nil
}
