// Package capabilities indexes agentic CLIs/apps and subscriptions on this
// machine, tracks plan/usage state across multiple subscriptions, and routes
// work to the best available agent for each role.
package capabilities

import "time"

// AuthInfo is the safe, non-secret description of a CLI's login state.
type AuthInfo struct {
	Configured bool              `json:"configured"`
	Source     string            `json:"source,omitempty"`
	Account    string            `json:"account,omitempty"`
	Email      string            `json:"email,omitempty"`
	Org        string            `json:"org,omitempty"`
	Plan       string            `json:"plan,omitempty"`
	Tier       string            `json:"tier,omitempty"`
	AuthMode   string            `json:"auth_mode,omitempty"`
	Detail     map[string]string `json:"detail,omitempty"`
}

// ToolSpec is the static capability metadata for a known agentic CLI/app/API.
type ToolSpec struct {
	ID          string
	Label       string
	Kind        string // cli, app, api
	Binary      string
	AppPath     string
	VersionArgs []string
	RunArgs     []string // {prompt} is replaced by the prompt
	InstallCmd  string
	UpgradeCmd  string
	LoginHint   string
	Roles       map[string]float64
	CostTier    string // subscription, cheap, overage, free
}

// ToolState is a scanned tool plus its spec and derived health.
type ToolState struct {
	ID         string             `json:"id"`
	Label      string             `json:"label"`
	Kind       string             `json:"kind"`
	Path       string             `json:"path,omitempty"`
	Version    string             `json:"version,omitempty"`
	Present    bool               `json:"present"`
	Runnable   bool               `json:"runnable"`
	Auth       AuthInfo           `json:"auth"`
	Roles      map[string]float64 `json:"roles,omitempty"`
	CostTier   string             `json:"cost_tier,omitempty"`
	Health     string             `json:"health"` // ready, needs_login, app, missing, error
	InstallCmd string             `json:"install_cmd,omitempty"`
	UpgradeCmd string             `json:"upgrade_cmd,omitempty"`
	LoginHint  string             `json:"login_hint,omitempty"`
	Notes      string             `json:"notes,omitempty"`
	CheckedAt  time.Time          `json:"checked_at"`
}

// Plan is one subscription/account for a tool. There can be several per tool
// (multi-sub) with different status, limits, and priority.
type Plan struct {
	ID         string     `json:"id"`
	Tool       string     `json:"tool"`
	Label      string     `json:"label"`
	PlanName   string     `json:"plan_name,omitempty"`
	Account    string     `json:"account,omitempty"`
	Status     string     `json:"status"` // active, waiting, overage, exhausted, paused
	OAuth      bool       `json:"oauth"`
	Priority   int        `json:"priority,omitempty"`
	Used       float64    `json:"used,omitempty"`
	Limit      float64    `json:"limit,omitempty"`
	Unit       string     `json:"unit,omitempty"`
	ResetAt    *time.Time `json:"reset_at,omitempty"`
	Overage    bool       `json:"overage,omitempty"`
	CostTier   string     `json:"cost_tier,omitempty"`
	Notes      string     `json:"notes,omitempty"`
	Source     string     `json:"source,omitempty"`
	Updated    time.Time  `json:"updated"`
	AutoSynced bool       `json:"auto_synced,omitempty"`
	// Failure state for runtime demotion/backoff (persisted across scans/runs).
	Failures     int        `json:"failures,omitempty"`
	LastError    string     `json:"last_error,omitempty"`
	BackoffUntil *time.Time `json:"backoff_until,omitempty"`
}

// UsageEvent is one routed execution outcome (no prompt text stored).
type UsageEvent struct {
	Time       time.Time `json:"time"`
	Role       string    `json:"role"`
	Tool       string    `json:"tool"`
	PlanID     string    `json:"plan_id,omitempty"`
	PromptHash string    `json:"prompt_hash,omitempty"`
	Chars      int       `json:"chars,omitempty"`
	LatencyMs  int64     `json:"latency_ms"`
	OK         bool      `json:"ok"`
	Error      string    `json:"error,omitempty"`
	Remote     string    `json:"remote,omitempty"`
}

// PeerState is a remote machine's indexed capabilities from SSH.
type PeerState struct {
	Host      string               `json:"host"`
	ScannedAt time.Time            `json:"scanned_at"`
	Error     string               `json:"error,omitempty"`
	Tools     map[string]ToolState `json:"tools,omitempty"`
	Plans     []Plan               `json:"plans,omitempty"`
}

// State is the persisted capability registry.
type State struct {
	Version   int                  `json:"version"`
	Updated   time.Time            `json:"updated"`
	Host      string               `json:"host,omitempty"`
	Directive string               `json:"directive,omitempty"`
	Tools     map[string]ToolState `json:"tools"`
	Plans     []Plan               `json:"plans"`
	Peers     map[string]PeerState `json:"peers,omitempty"`
}

// Candidate is a scored routing candidate.
type Candidate struct {
	Tool      string   `json:"tool"`
	Label     string   `json:"label"`
	Role      string   `json:"role"`
	Score     float64  `json:"score"`
	RoleScore float64  `json:"role_score"`
	PlanID    string   `json:"plan_id,omitempty"`
	PlanName  string   `json:"plan_name,omitempty"`
	PlanState string   `json:"plan_state,omitempty"`
	Auth      string   `json:"auth,omitempty"`
	CostTier  string   `json:"cost_tier,omitempty"`
	Health    string   `json:"health"`
	Runnable  bool     `json:"runnable"`
	Reasons   []string `json:"reasons,omitempty"`
}

// RouteDecision is the ranked result for a role.
type RouteDecision struct {
	Role      string      `json:"role"`
	Chosen    *Candidate  `json:"chosen,omitempty"`
	Ranked    []Candidate `json:"ranked"`
	Generated time.Time   `json:"generated"`
}

const (
	StatusActive    = "active"
	StatusWaiting   = "waiting"
	StatusOverage   = "overage"
	StatusExhausted = "exhausted"
	StatusPaused    = "paused"
)

var RoleNames = []string{"reviewer", "adversarial", "coder", "planner", "researcher", "summarizer", "bulk", "default"}
