package api

// ADR-0010: GET /api/observability aggregates gateway Stats,
// approval audit and retained records in one authenticated query.

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	appapprovals "lever/internal/app/approvals"
	appobservability "lever/internal/app/observability"
	"lever/internal/infrastructure/config"
	"lever/internal/model/gateway"
	"lever/internal/model/provider"
	"lever/internal/observability/obs"
	"lever/internal/policy/approval"
)

type obsFakeClient struct{}

func (obsFakeClient) Chat(ctx context.Context, s, u string, m int) (string, error) {
	return "ok", nil
}
func (obsFakeClient) ChatConversation(ctx context.Context, s string, msgs []provider.ConvMessage, o provider.ConvOptions) (provider.ConvResult, error) {
	return provider.ConvResult{Text: "ok", PromptTokens: 7, CompletionTokens: 3}, nil
}
func (obsFakeClient) Probe(ctx context.Context) map[string]any { return map[string]any{"ok": true} }
func (obsFakeClient) TestConnection(ctx context.Context) provider.TestResult {
	return provider.TestResult{OK: true}
}
func (obsFakeClient) Settings() provider.Settings { return provider.Settings{} }

func TestObservabilityEndpointAggregates(t *testing.T) {
	dataDir := t.TempDir()
	cfg := &config.Config{}
	cfg.UI.Mode = "local"
	cfg.UI.Listen = "127.0.0.1:8787"
	recorder := obs.NewRecorder(0)
	gw := gateway.New(obsFakeClient{}, nil)
	gw.SetObserver(recorder.Add)
	engine := approval.NewEngine(nil)
	srv := New(Options{CFOrigin: cfg.UI.CFOrigin, WorkspaceDir: cfg.WorkspaceDir, HasWorkspace: true, Log: stubLogger{}, Metrics: obs.NewMetrics(), Bus: obs.NewBus(), DataDir: dataDir}).
		WithServices(&Services{Approvals: &appapprovals.Service{Engine: engine}, Observability: &appobservability.Service{Gateway: gw, Approvals: &appapprovals.Service{Engine: engine}, Recorder: recorder, Metrics: obs.NewMetrics(), Bus: obs.NewBus()}})
	h := srv.Handler()
	cookie := setupAndLogin(t, h, dataDir)

	// One model call inside a workflow/node trace + one approval
	// card decided, so every report section has content.
	ctx := obs.WithTrace(context.Background(), obs.Trace{WorkflowID: "w1", NodeID: "n1"})
	if _, err := gw.ChatConversation(ctx, "workflow-n1", "", nil, provider.ConvOptions{}, nil); err != nil {
		t.Fatal(err)
	}
	card, err := engine.Create(approval.Request{
		ID: "ap-w1-n1", WorkflowID: "w1", NodeID: "n1", Title: "write file", Risk: "L2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Decide(card.ID, true, "owner", ""); err != nil {
		t.Fatal(err)
	}
	recorder.Add(obs.Record{Kind: obs.KindApproval, Name: "approved", Status: "approved",
		Trace: obs.Trace{WorkflowID: "w1", NodeID: "n1", ApprovalID: card.ID}})

	if rec := doReq(t, h, "GET", "/api/observability", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth observability = %d, want 401", rec.Code)
	}
	rec := doReq(t, h, "GET", "/api/observability?workflow_id=w1", "", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("observability = %d body=%s", rec.Code, rec.Body.String())
	}
	var rep obs.Report
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Model == nil || rep.Model.Calls != 1 || rep.Model.PromptTokens != 7 ||
		rep.Model.Models["default"].CompletionTokens != 3 {
		t.Fatalf("model section = %+v", rep.Model)
	}
	if rep.Approvals.Counts["approved"] != 1 || len(rep.Approvals.Recent) != 1 ||
		rep.Approvals.Recent[0].DecidedBy != "owner" {
		t.Fatalf("approval audit = %+v", rep.Approvals)
	}
	if len(rep.Records) != 2 || rep.Records[0].Kind != obs.KindModel ||
		rep.Records[1].Kind != obs.KindApproval {
		t.Fatalf("chain records = %+v", rep.Records)
	}
	if rep.Metrics["queue_depth"] == nil || rep.Summary.ByKind[obs.KindModel] != 1 {
		t.Fatalf("metrics/summary = %v %+v", rep.Metrics, rep.Summary)
	}
}

// Restart durability: records persisted by one Recorder instance
// are loaded by the next and served by GET /api/observability
// without any new record arriving first.
func TestObservabilityEndpointSurvivesRestart(t *testing.T) {
	dataDir := t.TempDir()
	cfg := &config.Config{}
	cfg.UI.Mode = "local"
	cfg.UI.Listen = "127.0.0.1:8787"
	path := filepath.Join(dataDir, "observability.jsonl")

	recorder, err := obs.NewPersistentRecorder(0, obs.PersistOptions{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Options{CFOrigin: cfg.UI.CFOrigin, WorkspaceDir: cfg.WorkspaceDir, HasWorkspace: true, Log: stubLogger{}, Metrics: obs.NewMetrics(), Bus: obs.NewBus(), DataDir: dataDir}).
		WithServices(&Services{Observability: &appobservability.Service{Recorder: recorder}})
	h := srv.Handler()
	setupAndLogin(t, h, dataDir)
	recorder.Add(obs.Record{Kind: obs.KindModel, Name: "chat", Status: "ok",
		PromptTokens: 5, Trace: obs.Trace{WorkflowID: "w-before-restart", NodeID: "n1"}})
	recorder.Close() // clean shutdown flush

	// "Restart": fresh recorder (loads history) + fresh server.
	recorder2, err := obs.NewPersistentRecorder(0, obs.PersistOptions{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer recorder2.Close()
	srv2 := New(Options{CFOrigin: cfg.UI.CFOrigin, WorkspaceDir: cfg.WorkspaceDir, HasWorkspace: true, Log: stubLogger{}, Metrics: obs.NewMetrics(), Bus: obs.NewBus(), DataDir: dataDir}).
		WithServices(&Services{Observability: &appobservability.Service{Recorder: recorder2}})
	h2 := srv2.Handler()
	login := doReq(t, h2, "POST", "/api/login", `{"password":"correct-horse-1"}`)
	if login.Code != http.StatusOK {
		t.Fatalf("login after restart = %d body=%s", login.Code, login.Body.String())
	}
	cookie2 := sessionCookieFrom(t, login)
	rec := doReq(t, h2, "GET", "/api/observability?workflow_id=w-before-restart", "", cookie2)
	if rec.Code != http.StatusOK {
		t.Fatalf("observability after restart = %d body=%s", rec.Code, rec.Body.String())
	}
	var rep obs.Report
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Records) != 1 || rep.Records[0].Kind != obs.KindModel ||
		rep.Records[0].PromptTokens != 5 || rep.Summary.Retained != 1 {
		t.Fatalf("records after restart = %+v summary=%+v", rep.Records, rep.Summary)
	}
}
