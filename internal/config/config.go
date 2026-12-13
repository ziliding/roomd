// Package config loads roomd's YAML config into typed structs and validates
// it at startup. Secrets are never in the file: it names environment
// variables, and Load resolves them so a missing secret fails fast. The one
// exception is a provider's token_file (auth: chatgpt), an OAuth token file
// roomd rewrites when it refreshes the token: Load resolves its path, and
// internal/native reads it at startup.
//
// Every model-driven participant is an agent (agents.go): one with a seat
// is a bot in rooms, one without is headless and runs delegated tasks.
// Validation enforces the rules of docs/design/agents.md. The old shape (bots, workers, tasks) is converted to agents
// (legacy.go) and listed in Config.LegacyKeys; a config mixing both shapes
// is refused. The router and the summary model name a provider; their old
// inline base_url and key_env are still accepted and listed there too.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/ziliding/hermes-roomd/internal/checkin"
	"github.com/ziliding/hermes-roomd/internal/roster"
)

// MsgType is the Matrix msgtype roomd posts bot replies with.
type MsgType string

const (
	MsgText   MsgType = "m.text"
	MsgNotice MsgType = "m.notice"
)

// Router configures the optional LLM turn router (phase 2). With Enabled
// false (or the block absent) roomd uses the deterministic turn rules alone
// and nothing here is validated.
type Router struct {
	Enabled bool `yaml:"enabled"`
	// Provider names the endpoint (a key of providers, with api: chat);
	// roomd posts to its /chat/completions.
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
	// BaseURL and KeyEnv are the old inline endpoint, accepted instead of
	// Provider for one release. After Load, BaseURL and Key hold the
	// effective endpoint either way.
	BaseURL string        `yaml:"base_url"`
	KeyEnv  string        `yaml:"key_env"`
	Timeout time.Duration `yaml:"timeout"` // per router call; on timeout the turn rules decide
	Window  int           `yaml:"window"`  // how many recent transcript messages the router sees
	// JSONMode sends response_format {"type":"json_object"}. Default true;
	// set false for endpoints that reject the parameter.
	JSONMode *bool `yaml:"json_mode"`
	// LogFile, if set, gets one JSON line per router call (input, output,
	// model, latency, tokens), for building an eval set. Relative to the
	// config file's folder.
	LogFile string `yaml:"log_file"`

	Key string `yaml:"-"` // the provider's key, or resolved from KeyEnv
}

// Memory configures the shared group bank in Hindsight (phase 3). Only
// roomd reads and writes it. With Enabled false (or the block absent) roomd
// behaves exactly as before and nothing here is validated.
type Memory struct {
	Enabled bool `yaml:"enabled"`
	// APIURL is the Hindsight server, without /v1 (e.g. http://localhost:8888).
	APIURL    string       `yaml:"api_url"`
	BankID    string       `yaml:"bank_id"`
	APIKeyEnv string       `yaml:"api_key_env"` // optional; a local Hindsight needs no key
	Recall    MemoryRecall `yaml:"recall"`
	Retain    MemoryRetain `yaml:"retain"`

	APIKey string `yaml:"-"` // resolved from APIKeyEnv when set
}

// MemoryRecall bounds the recall done before each called bot turn.
type MemoryRecall struct {
	Enabled   *bool         `yaml:"enabled"`    // default true (when memory is enabled)
	MaxTokens int           `yaml:"max_tokens"` // Hindsight max_tokens for the results
	Budget    string        `yaml:"budget"`     // low | mid | high
	Timeout   time.Duration `yaml:"timeout"`    // on timeout the turn goes ahead without memory
	// MinScore drops results whose relevance (reranker score, else final
	// score) is below it. Recall always returns its best matches, related
	// or not; this floor is what lets an off-topic turn get no block.
	MinScore *float64 `yaml:"min_score"`
}

// CheckIn configures check-ins: once a room has been quiet for after, one
// bot is asked to start something. It appears at the top level and in a
// room; each field a room leaves out takes the top level's.
type CheckIn struct {
	Enabled *bool     `yaml:"enabled"` // default false
	After   *Duration `yaml:"after"`   // quiet time before a check-in (default 3h)
	// Jitter moves each check-in by a random amount up to this much, earlier
	// or later (default 0).
	Jitter *Duration `yaml:"jitter"`
	// QuietHours ("23:00-07:00") is a daily span when no check-in starts; one
	// that falls due inside it waits for its end. "" (default): none.
	QuietHours *string `yaml:"quiet_hours"`
	// Timezone is the IANA zone quiet_hours are read in (default: the host's
	// local time, which is usually UTC in a container).
	Timezone *string `yaml:"timezone"`
	// MaxUnanswered stops check-ins after this many in a row with no user
	// message in between (default 2; 0: no limit).
	MaxUnanswered *int `yaml:"max_unanswered"`
}

// CheckInConfig is the check-in configuration in effect for one room.
type CheckInConfig struct {
	Enabled       bool
	Schedule      checkin.Schedule
	MaxUnanswered int
}

// RetainMode is how a finished conversation is written to the group bank.
type RetainMode string

const (
	RetainSummary    RetainMode = "summary"    // a filtered summary written by the summary model (default: the router's)
	RetainTranscript RetainMode = "transcript" // the attributed raw messages
)

// MemoryRetain configures the one write per idle conversation.
type MemoryRetain struct {
	Enabled     *bool         `yaml:"enabled"` // default true (when memory is enabled)
	Mode        RetainMode    `yaml:"mode"`
	IdleMinutes int           `yaml:"idle_minutes"` // quiet time before a conversation is written
	MinMessages int           `yaml:"min_messages"` // shorter conversations are skipped
	Timeout     time.Duration `yaml:"timeout"`      // per summarizer call and per retain call
	// Summary is the model that writes summary-mode notes. Its provider
	// and its model each default to the router's, so configs without this
	// block keep working.
	Summary SummaryModel `yaml:"summary"`
}

// SummaryModel is an OpenAI-compatible chat model. After Load, BaseURL,
// Model and Key hold the effective values (router defaults filled in).
type SummaryModel struct {
	Provider string `yaml:"provider"` // a key of providers, with api: chat
	Model    string `yaml:"model"`
	// BaseURL and KeyEnv are the old inline endpoint, accepted instead of
	// Provider for one release; each one left empty takes the router's.
	BaseURL string `yaml:"base_url"` // includes /v1
	KeyEnv  string `yaml:"key_env"`

	Key string `yaml:"-"` // the provider's key, or resolved from the effective key_env
}

// RecallOn reports whether recall runs (memory on and recall not disabled).
func (m Memory) RecallOn() bool { return m.Enabled && (m.Recall.Enabled == nil || *m.Recall.Enabled) }

// RetainOn reports whether retain runs (memory on and retain not disabled).
func (m Memory) RetainOn() bool { return m.Enabled && (m.Retain.Enabled == nil || *m.Retain.Enabled) }

// Room is one group room. In YAML it is either a plain room id string
// (every setting at its default) or a mapping. The room settings live only
// here; check_in and memory also have a top-level block whose values a room
// overrides.
type Room struct {
	ID string `yaml:"id"`
	// Transport is how the room's messages arrive and leave: TransportMatrix
	// (default) or TransportStage (a desk room, served by the stage API).
	Transport   string   `yaml:"transport"`
	Name        string   `yaml:"name"`     // a label for logs; optional
	Bots        []string `yaml:"bots"`     // the cast: seated agents taking part (default: every seated agent)
	Notifier    string   `yaml:"notifier"` // the agent that posts roomd's notices here (default: the first in the cast)
	MaxBotTurns int      `yaml:"max_bot_turns"`
	// BackgroundAfter: a run still going after this long continues in the
	// background and the room moves on (nil: DefaultBackgroundAfter; 0:
	// never hand a run off to the background).
	BackgroundAfter *Duration `yaml:"background_after"`
	RulesFile       string    `yaml:"rules_file"` // this room's group rules (default: DefaultRulesFile)
	// Router: false makes the turn rules decide in this room while
	// router.enabled is on (nil: follow router.enabled). See RouterOn.
	Router  *bool      `yaml:"router"`
	Memory  RoomMemory `yaml:"memory"`
	CheckIn CheckIn    `yaml:"check_in"` // overrides the top-level check_in

	Rules         string        `yaml:"-"` // contents of the effective rules file
	CheckInConfig CheckInConfig `yaml:"-"` // the effective check_in, resolved by validation
}

// RoomMemory overrides the memory settings for one room. memory.enabled
// stays the global switch.
type RoomMemory struct {
	BankID string `yaml:"bank_id"` // default: memory.bank_id
	Recall struct {
		Enabled *bool `yaml:"enabled"`
	} `yaml:"recall"`
	Retain struct {
		Enabled     *bool `yaml:"enabled"`
		IdleMinutes int   `yaml:"idle_minutes"`
		MinMessages int   `yaml:"min_messages"`
	} `yaml:"retain"`
}

// UnmarshalYAML accepts a plain room id string or a mapping.
func (r *Room) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		return n.Decode(&r.ID)
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == "listener" {
			return fmt.Errorf("room at line %d: listener is now called notifier", n.Content[i].Line)
		}
	}
	type plain Room // no UnmarshalYAML: avoids recursion
	// Node.Decode does not inherit KnownFields, so re-decode strictly: a
	// misspelt room setting must fail at startup, like any other field.
	raw, err := yaml.Marshal(n)
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode((*plain)(r)); err != nil {
		// The re-decoded text starts at line 1, so name the file line here.
		return fmt.Errorf("room at line %d: %w", n.Line, err)
	}
	return nil
}

// Room transports.
const (
	TransportMatrix = "matrix"
	TransportStage  = "stage"
)

// Desk reports whether r is a desk room: a room served by the stage API
// instead of Matrix.
func (r *Room) Desk() bool { return r.Transport == TransportStage }

// Label names a room in logs: its name, else its id.
func (r *Room) Label() string {
	if r.Name != "" {
		return r.Name
	}
	return r.ID
}

// RoomMemoryConfig is the memory configuration in effect for one room.
type RoomMemoryConfig struct {
	BankID      string
	Recall      bool
	Retain      bool
	IdleMinutes int
	MinMessages int
}

// MemoryFor resolves the memory settings for room (top level + overrides).
func (c *Config) MemoryFor(r *Room) RoomMemoryConfig {
	m := c.Memory
	out := RoomMemoryConfig{
		BankID: m.BankID, Recall: m.RecallOn(), Retain: m.RetainOn(),
		IdleMinutes: m.Retain.IdleMinutes, MinMessages: m.Retain.MinMessages,
	}
	o := r.Memory
	if o.BankID != "" {
		out.BankID = o.BankID
	}
	if o.Recall.Enabled != nil {
		out.Recall = m.Enabled && *o.Recall.Enabled
	}
	if o.Retain.Enabled != nil {
		out.Retain = m.Enabled && *o.Retain.Enabled
	}
	if o.Retain.IdleMinutes > 0 {
		out.IdleMinutes = o.Retain.IdleMinutes
	}
	if o.Retain.MinMessages > 0 {
		out.MinMessages = o.Retain.MinMessages
	}
	return out
}

// RoomIDs returns the configured room ids in config order.
func (c *Config) RoomIDs() []string {
	ids := make([]string, 0, len(c.Rooms))
	for _, r := range c.Rooms {
		ids = append(ids, r.ID)
	}
	return ids
}

// DeskRoomIDs returns the desk rooms' ids in config order.
func (c *Config) DeskRoomIDs() []string {
	var ids []string
	for _, r := range c.Rooms {
		if r.Desk() {
			ids = append(ids, r.ID)
		}
	}
	return ids
}

// MatrixRoomsOf returns the ids of the Matrix rooms the seated agent bot
// is in, in config order. Desk rooms are left out: they need no sync loop
// and no Matrix membership.
func (c *Config) MatrixRoomsOf(bot string) []string {
	var ids []string
	for _, r := range c.Rooms {
		if !r.Desk() && slices.Contains(r.Bots, bot) {
			ids = append(ids, r.ID)
		}
	}
	return ids
}

// Config is the whole roomd configuration.
type Config struct {
	Homeserver    string  `yaml:"homeserver"`
	User          string  `yaml:"user"`
	UserDisplay   string  `yaml:"user_display"`
	Rooms         []*Room `yaml:"rooms"`
	MaxDeltaLines int     `yaml:"max_delta_lines"`
	// GroupWords address every bot at once ("你们", "everyone"); each then
	// owes the user a reply. Absent: roster.DefaultGroupWords; []: none.
	GroupWords    []string      `yaml:"group_words"`
	MsgType       MsgType       `yaml:"msgtype"`
	StateDB       string        `yaml:"state_db"`
	HermesTimeout time.Duration `yaml:"hermes_timeout"`
	// MediaDirs are the directories roomd may read image files from when a
	// bot's reply names one (absolute paths; empty: never read files).
	MediaDirs []string `yaml:"media_dirs"`
	// Providers are the model endpoints native agents call, by name.
	Providers map[string]*Provider `yaml:"providers"`
	// Agents are every model-driven participant, by name: those with a seat
	// are in rooms, those without one only run tasks delegated to them.
	Agents     map[string]*Agent `yaml:"agents"`
	Delegation Delegation        `yaml:"delegation"`
	Router     Router            `yaml:"router"`
	Memory     Memory            `yaml:"memory"`
	CheckIn    CheckIn           `yaml:"check_in"`
	Encryption Encryption        `yaml:"encryption"`
	Tracing    Tracing           `yaml:"tracing"`
	// Search is the web search API behind the search tool.
	Search Search `yaml:"search"`
	// Stage is the stage API's HTTP server (nil: no stage API). Required
	// when any room is a desk room.
	Stage *Stage `yaml:"stage"`

	// LegacyKeys names the old-shape keys that Parse converted: bots,
	// workers, tasks and the keys inside them, and an inline base_url or
	// key_env on the router or the summary model. Empty for a config in the
	// current shape. roomd logs them once at startup.
	LegacyKeys []string `yaml:"-"`
}

// Search is the backend the search tool calls. It is required, and
// validated, when an agent lists search; otherwise it is ignored.
type Search struct {
	API string `yaml:"api"` // chatgpt (default) | brave
	// Provider (a provider with api: responses) and Model run each search
	// with api: chatgpt.
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
	// BaseURL and KeyEnv are the Brave Search API's, with api: brave.
	BaseURL string `yaml:"base_url"` // default DefaultBraveBaseURL
	KeyEnv  string `yaml:"key_env"`

	P   *Provider `yaml:"-"` // the provider Provider names
	Key string    `yaml:"-"` // resolved from KeyEnv
}

// Stage configures the stage API: the HTTP server desk rooms are served by.
// A request to it starts agent runs with tools, so it listens only on a
// named host and every request carries the bearer token.
type Stage struct {
	// Listen is host:port. The host is required and must not be an
	// unspecified address (0.0.0.0, ::): loopback or a tailnet address.
	Listen   string `yaml:"listen"`
	TokenEnv string `yaml:"token_env"` // the env var holding the bearer token

	Token string `yaml:"-"` // resolved from TokenEnv
}

// Search backends.
const (
	SearchChatGPT = "chatgpt"
	SearchBrave   = "brave"
)

// DefaultBraveBaseURL is search.base_url for api brave.
const DefaultBraveBaseURL = "https://api.search.brave.com/res/v1"

// Tracing exports OpenTelemetry spans over OTLP/HTTP (internal/tracing).
// With Enabled false (or the block absent) nothing here is validated and no
// span leaves the process.
type Tracing struct {
	Enabled bool `yaml:"enabled"`
	// Endpoint is the collector's base URL; roomd posts to
	// Endpoint/v1/traces (Phoenix: http://host:6006).
	Endpoint string `yaml:"endpoint"`
	Project  string `yaml:"project"` // the Phoenix project (default DefaultTracingProject)
	// APIKeyEnv optionally names the env var whose value is sent as
	// "Authorization: Bearer <key>".
	APIKeyEnv string `yaml:"api_key_env"`

	APIKey string `yaml:"-"` // resolved from APIKeyEnv
}

// DefaultTracingProject is tracing.project when it names none.
const DefaultTracingProject = "roomd"

// Encryption lets every bot read and post in end-to-end encrypted rooms
// (docs/design/e2ee.md). With Enabled false (or the block absent) a joined
// encrypted room stops startup and nothing here is validated.
type Encryption struct {
	Enabled bool `yaml:"enabled"`
	// PickleKeyEnv names the env var holding the secret that encrypts the
	// stored Olm account and Megolm sessions.
	PickleKeyEnv string `yaml:"pickle_key_env"`
	// StoreDir holds one SQLite crypto store per bot, <bot>.db. Relative to
	// the config file's folder.
	StoreDir string `yaml:"store_dir"`

	PickleKey string `yaml:"-"` // resolved from PickleKeyEnv
}

// StoreOf is bot key's crypto store file.
func (e Encryption) StoreOf(key string) string {
	return filepath.Join(e.StoreDir, key+".db")
}

// DefaultCryptoStoreDir is encryption.store_dir when the config names none,
// relative to the config's directory.
const DefaultCryptoStoreDir = "crypto"

// DefaultRulesFile is a room's rules_file when it names none, relative to
// the config's directory.
const DefaultRulesFile = "rules/rules.md"

// movedToRooms names the top-level keys that are now room settings.
var movedToRooms = map[string]string{
	"listener":         "notifier",
	"group_rules_file": "rules_file",
	"max_bot_turns":    "max_bot_turns",
	"background_after": "background_after",
}

// Defaults applied when a field is left zero.
const (
	DefaultMaxBotTurns     = 2
	DefaultMaxDeltaLines   = 40
	DefaultHermesTimeout   = 5 * time.Minute
	DefaultBackgroundAfter = 20 * time.Second
	DefaultRouterTimeout   = 15 * time.Second
	DefaultRouterWindow    = 12

	DefaultNativeMaxMessages = 60
	DefaultNativeDropTo      = 30
	DefaultMaxToolRounds     = 4
	// DefaultHeadlessMaxToolRounds is max_tool_rounds for a headless native
	// agent, whose tasks take many tool calls.
	DefaultHeadlessMaxToolRounds = 40
	// DefaultOutputMaxChars is output_max_chars for an agent with
	// workspace tools.
	DefaultOutputMaxChars = 16000
	DefaultMaxOpenTasks   = 3

	DefaultAgentTimeout      = 30 * time.Minute
	DefaultTaskPollEvery     = 5 * time.Second
	DefaultResultInlineChars = 4000
	DefaultResultMaxChars    = 8000
	DefaultMaxDepth          = 3

	DefaultMemoryBank        = "roomd-group"
	DefaultRecallMaxTokens   = 400
	DefaultRecallBudget      = "low"
	DefaultRecallTimeout     = 3 * time.Second
	DefaultRecallMinScore    = 0.25
	DefaultRetainIdleMinutes = 30
	DefaultRetainMinMessages = 4
	DefaultRetainTimeout     = 2 * time.Minute
	DefaultRetainMode        = RetainSummary

	DefaultCheckInAfter         = 3 * time.Hour
	DefaultCheckInMaxUnanswered = 2
	// MinCheckInAfter keeps a typo ("3m" for "3h") from making the bots chatter.
	MinCheckInAfter = 10 * time.Minute
)

// agentNameRe: models write agent names in tool calls, and a seated
// agent's name is part of its session ids.
var agentNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// Load reads, defaults, resolves env secrets and validates the config at path.
// Relative paths (state_db, encryption.store_dir, rules and persona files,
// token_file) resolve against the config's directory.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := Parse(raw, os.LookupEnv)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	dir := filepath.Dir(path)
	if !filepath.IsAbs(cfg.StateDB) {
		cfg.StateDB = filepath.Join(dir, cfg.StateDB)
	}
	if !filepath.IsAbs(cfg.Encryption.StoreDir) {
		cfg.Encryption.StoreDir = filepath.Join(dir, cfg.Encryption.StoreDir)
	}
	if cfg.Router.LogFile != "" && !filepath.IsAbs(cfg.Router.LogFile) {
		cfg.Router.LogFile = filepath.Join(dir, cfg.Router.LogFile)
	}
	var errs []error
	tokenFiles := map[string]string{} // resolved token_file → provider
	for _, name := range slices.Sorted(maps.Keys(cfg.Providers)) {
		p := cfg.Providers[name]
		if p == nil || p.TokenFile == "" {
			continue
		}
		if !filepath.IsAbs(p.TokenFile) {
			p.TokenFile = filepath.Join(dir, p.TokenFile)
		}
		if prev, dup := tokenFiles[p.TokenFile]; dup {
			errs = append(errs, fmt.Errorf("providers.%s.token_file %s is also providers.%s's: one provider owns one token file, so two never refresh the same token", name, p.TokenFile, prev))
		}
		tokenFiles[p.TokenFile] = name
	}
	for _, name := range cfg.AgentNames() {
		a := cfg.Agents[name]
		if n := a.Native; n != nil {
			n.Prompt = readText(dir, &n.PromptFile, "agents."+name+".native.prompt_file", &errs)
		}
		if a.InstructionsFile != "" {
			a.Instructions = readText(dir, &a.InstructionsFile, "agents."+name+".instructions_file", &errs)
		}
	}
	for _, r := range cfg.Rooms {
		if !filepath.IsAbs(r.RulesFile) {
			r.RulesFile = filepath.Join(dir, r.RulesFile)
		}
		raw, err := os.ReadFile(r.RulesFile)
		if err != nil {
			errs = append(errs, fmt.Errorf("room %s: rules_file: %w", r.Label(), err))
			continue
		}
		if r.Rules = strings.TrimSpace(string(raw)); r.Rules == "" {
			errs = append(errs, fmt.Errorf("room %s: rules_file %s is empty", r.Label(), r.RulesFile))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// readText reads the file at *path (made absolute against dir) and returns
// its trimmed contents; a missing or empty file is an error under key.
func readText(dir string, path *string, key string, errs *[]error) string {
	if !filepath.IsAbs(*path) {
		*path = filepath.Join(dir, *path)
	}
	raw, err := os.ReadFile(*path)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("%s: %w", key, err))
		return ""
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		*errs = append(*errs, fmt.Errorf("%s %s is empty", key, *path))
	}
	return text
}

func isHTTPURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

// Parse decodes and validates YAML. lookupEnv resolves secret env vars.
func Parse(raw []byte, lookupEnv func(string) (string, bool)) (*Config, error) {
	var top map[string]any
	if err := yaml.Unmarshal(raw, &top); err == nil {
		var moved []string
		for k, to := range movedToRooms {
			if _, ok := top[k]; ok {
				moved = append(moved, fmt.Sprintf("%s (now rooms[].%s)", k, to))
			}
		}
		if len(moved) > 0 {
			sort.Strings(moved)
			return nil, fmt.Errorf("these top-level keys are room settings now; set them in each room: %s", strings.Join(moved, ", "))
		}
	}
	if err := checkShape(top); err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var f file
	if err := dec.Decode(&f); err != nil {
		return nil, err
	}
	cfg := f.Config
	if err := f.Legacy.convert(&cfg); err != nil {
		return nil, err
	}
	cfg.LegacyKeys = append(cfg.LegacyKeys, cfg.inlineEndpointKeys()...)
	sort.Strings(cfg.LegacyKeys)
	cfg.applyDefaults()
	if err := cfg.validate(lookupEnv); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.MaxDeltaLines == 0 {
		c.MaxDeltaLines = DefaultMaxDeltaLines
	}
	if c.GroupWords == nil {
		c.GroupWords = roster.DefaultGroupWords
	}
	if c.MsgType == "" {
		c.MsgType = MsgText
	}
	if c.StateDB == "" {
		c.StateDB = "roomd.db"
	}
	if c.Encryption.StoreDir == "" {
		c.Encryption.StoreDir = DefaultCryptoStoreDir
	}
	if c.HermesTimeout == 0 {
		c.HermesTimeout = DefaultHermesTimeout
	}
	if c.UserDisplay == "" {
		c.UserDisplay = "Alex"
	}
	c.applyAgentDefaults()
	for _, r := range c.Rooms {
		if r == nil {
			continue
		}
		if len(r.Bots) == 0 {
			r.Bots = c.SeatedNames()
		} else {
			sort.Strings(r.Bots) // stable order, like SeatedNames
		}
		if r.MaxBotTurns == 0 {
			r.MaxBotTurns = DefaultMaxBotTurns
		}
		if r.BackgroundAfter == nil {
			d := Duration(DefaultBackgroundAfter)
			r.BackgroundAfter = &d
		}
		if r.Notifier == "" {
			r.Notifier = first(r.Bots)
		}
		if r.RulesFile == "" {
			r.RulesFile = DefaultRulesFile
		}
	}
	ci := &c.CheckIn
	ci.Enabled = orDefault(ci.Enabled, false)
	ci.After = orDefault(ci.After, Duration(DefaultCheckInAfter))
	ci.Jitter = orDefault(ci.Jitter, 0)
	ci.QuietHours = orDefault(ci.QuietHours, "")
	ci.Timezone = orDefault(ci.Timezone, "")
	ci.MaxUnanswered = orDefault(ci.MaxUnanswered, DefaultCheckInMaxUnanswered)
	for _, r := range c.Rooms {
		if r == nil {
			continue
		}
		rc := &r.CheckIn
		rc.Enabled = inherit(rc.Enabled, ci.Enabled)
		rc.After = inherit(rc.After, ci.After)
		rc.Jitter = inherit(rc.Jitter, ci.Jitter)
		rc.QuietHours = inherit(rc.QuietHours, ci.QuietHours)
		rc.Timezone = inherit(rc.Timezone, ci.Timezone)
		rc.MaxUnanswered = inherit(rc.MaxUnanswered, ci.MaxUnanswered)
	}
	if c.Router.Timeout == 0 {
		c.Router.Timeout = DefaultRouterTimeout
	}
	if c.Router.Window == 0 {
		c.Router.Window = DefaultRouterWindow
	}
	if c.Router.JSONMode == nil {
		on := true
		c.Router.JSONMode = &on
	}
	m := &c.Memory
	if m.BankID == "" {
		m.BankID = DefaultMemoryBank
	}
	if m.Recall.MaxTokens == 0 {
		m.Recall.MaxTokens = DefaultRecallMaxTokens
	}
	if m.Recall.Budget == "" {
		m.Recall.Budget = DefaultRecallBudget
	}
	if m.Recall.Timeout == 0 {
		m.Recall.Timeout = DefaultRecallTimeout
	}
	if m.Recall.MinScore == nil {
		v := DefaultRecallMinScore
		m.Recall.MinScore = &v
	}
	if m.Retain.Mode == "" {
		m.Retain.Mode = DefaultRetainMode
	}
	if m.Retain.IdleMinutes == 0 {
		m.Retain.IdleMinutes = DefaultRetainIdleMinutes
	}
	if m.Retain.MinMessages == 0 {
		m.Retain.MinMessages = DefaultRetainMinMessages
	}
	if m.Retain.Timeout == 0 {
		m.Retain.Timeout = DefaultRetainTimeout
	}
}

func orDefault[T any](p *T, def T) *T {
	if p == nil {
		return &def
	}
	return p
}

func inherit[T any](p, top *T) *T {
	if p == nil {
		return top
	}
	return p
}

func first(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

func (c *Config) validate(lookupEnv func(string) (string, bool)) error {
	var errs []error
	fail := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if !strings.HasPrefix(c.Homeserver, "http://") && !strings.HasPrefix(c.Homeserver, "https://") {
		fail("homeserver must be an http(s) URL")
	}
	if !isMXID(c.User) {
		fail("user %q is not a Matrix user id", c.User)
	}
	if len(c.Rooms) == 0 {
		fail("rooms must list at least one room id")
	}
	seenRoom := map[string]bool{}
	for i, room := range c.Rooms {
		if room == nil {
			fail("rooms[%d] is empty", i)
			continue
		}
		r := room.ID
		switch room.Transport {
		case "", TransportMatrix:
			room.Transport = TransportMatrix
			// Room IDs are "!opaque:server" before room version 12 and "!<hash>"
			// (no server part) from v12 on; aliases ("#…") are not resolved.
			if len(r) < 2 || r[0] != '!' || strings.ContainsAny(r, " \t\n") {
				fail("room %q is not a room id (copy it from Room settings → Advanced; aliases are not resolved)", r)
			}
		case TransportStage:
			if !deskRoomIDRe.MatchString(r) {
				fail("desk room %q: its id is used in URLs and must match %s", r, deskRoomIDRe)
			}
			if c.Stage == nil {
				fail("desk room %q needs the stage block (stage.listen, stage.token_env)", r)
			}
		default:
			fail("room %q: transport must be %q or %q", r, TransportMatrix, TransportStage)
		}
		if seenRoom[r] {
			fail("room %q listed twice", r)
		}
		seenRoom[r] = true
	}
	if c.MaxDeltaLines < 1 {
		fail("max_delta_lines must be >= 1")
	}
	if c.MsgType != MsgText && c.MsgType != MsgNotice {
		fail("msgtype must be %q or %q", MsgText, MsgNotice)
	}
	for _, d := range c.MediaDirs {
		if !filepath.IsAbs(d) {
			fail("media_dirs: %q must be an absolute path", d)
		}
	}
	if c.HermesTimeout < 0 {
		fail("hermes_timeout must be positive")
	}
	c.validateAgents(lookupEnv, fail)
	if t := &c.Tracing; t.Enabled {
		if !isHTTPURL(t.Endpoint) {
			fail("tracing.endpoint must be an http(s) URL")
		}
		if t.Project == "" {
			t.Project = DefaultTracingProject
		}
		if t.APIKeyEnv != "" {
			t.APIKey = resolveEnv(lookupEnv, t.APIKeyEnv, "tracing.api_key_env", fail)
		}
	}
	c.validateRooms(fail)
	if st := c.Stage; st != nil {
		checkStageListen(st.Listen, fail)
		st.Token = resolveEnv(lookupEnv, st.TokenEnv, "stage.token_env", fail)
	}
	c.validateCheckIn(fail)
	if c.Router.Enabled {
		switch r := &c.Router; {
		case r.Provider != "" && (r.BaseURL != "" || r.KeyEnv != ""):
			fail("router.provider replaces router.base_url and router.key_env; remove them")
		case r.Provider != "":
			if p := c.chatProvider(r.Provider, "router.provider", fail); p != nil {
				r.BaseURL, r.Key = p.BaseURL, p.Key
			}
		case r.BaseURL == "" && r.KeyEnv == "":
			fail("router.provider is required when the router is enabled")
		default:
			if !isHTTPURL(r.BaseURL) {
				fail("router.base_url must be an http(s) URL")
			}
			r.Key = resolveEnv(lookupEnv, r.KeyEnv, "router.key_env", fail)
		}
		if strings.TrimSpace(c.Router.Model) == "" {
			fail("router.model is required when the router is enabled")
		}
		if c.Router.Timeout < 0 {
			fail("router.timeout must be positive")
		}
		if c.Router.Window < 1 {
			fail("router.window must be >= 1")
		}
	}
	c.validateMemory(lookupEnv, fail)
	if c.Encryption.Enabled {
		c.Encryption.PickleKey = resolveEnv(lookupEnv, c.Encryption.PickleKeyEnv, "encryption.pickle_key_env", fail)
	}
	return errors.Join(errs...)
}

func (c *Config) validateRooms(fail func(string, ...any)) {
	for _, r := range c.Rooms {
		if r == nil {
			continue
		}
		where := "room " + r.Label()
		inCast := map[string]bool{}
		for _, b := range r.Bots {
			c.checkSeated(where+": bots", b, fail)
			if inCast[b] {
				fail("%s: bots: %q listed twice", where, b)
			}
			inCast[b] = true
		}
		if c.checkSeated(where+": notifier", r.Notifier, fail) && !inCast[r.Notifier] {
			fail("%s: notifier %q is not in the room's bots %v (it must be in the room to post there)", where, r.Notifier, r.Bots)
		}
		if r.MaxBotTurns < 1 {
			fail("%s: max_bot_turns must be >= 1", where)
		}
		if r.BackgroundAfter != nil {
			checkBackgroundAfter(where+": background_after", time.Duration(*r.BackgroundAfter), c.HermesTimeout, fail)
		}
		if r.Memory.BankID != "" && !bankIDRe.MatchString(r.Memory.BankID) {
			fail("%s: memory.bank_id %q must match %s", where, r.Memory.BankID, bankIDRe)
		}
		if r.Memory.Retain.IdleMinutes < 0 || r.Memory.Retain.MinMessages < 0 {
			fail("%s: memory.retain.idle_minutes and min_messages must be positive", where)
		}
		if r.Router != nil && *r.Router && !c.Router.Enabled {
			fail("%s: router: true needs router.enabled (the router block configures the model)", where)
		}
	}
}

// RouterOn reports whether the LLM router plans turns in room r: router.enabled
// is on and the room does not set router: false. Otherwise the turn rules
// decide there.
func (c *Config) RouterOn(r *Room) bool {
	return c.Router.Enabled && (r.Router == nil || *r.Router)
}

// validateCheckIn resolves each room's check_in. A room that inherits every
// field shares the top level's, so its errors are reported once.
func (c *Config) validateCheckIn(fail func(string, ...any)) {
	top := c.CheckIn.resolve("check_in", fail)
	for _, r := range c.Rooms {
		switch {
		case r == nil:
		case r.CheckIn == c.CheckIn:
			r.CheckInConfig = top
		default:
			r.CheckInConfig = r.CheckIn.resolve("room "+r.Label()+": check_in", fail)
		}
	}
}

// resolve validates a check_in whose fields are all set (defaults applied)
// and returns it in effect. Nothing is checked when it is off.
func (ci CheckIn) resolve(where string, fail func(string, ...any)) CheckInConfig {
	out := CheckInConfig{Enabled: *ci.Enabled, MaxUnanswered: *ci.MaxUnanswered}
	if !out.Enabled {
		return CheckInConfig{}
	}
	after, jitter := time.Duration(*ci.After), time.Duration(*ci.Jitter)
	if after < MinCheckInAfter {
		fail("%s.after must be at least %v", where, MinCheckInAfter)
	}
	if jitter < 0 || jitter >= after {
		fail("%s.jitter must be 0 or more, and shorter than after (%v)", where, after)
	}
	quiet, err := checkin.ParseWindow(*ci.QuietHours)
	if err != nil {
		fail("%s.quiet_hours: %v", where, err)
	}
	loc := time.Local
	if tz := strings.TrimSpace(*ci.Timezone); tz != "" {
		if loc, err = time.LoadLocation(tz); err != nil {
			fail("%s.timezone: %v", where, err)
		}
	}
	if out.MaxUnanswered < 0 {
		fail("%s.max_unanswered must be 0 (no limit) or more", where)
	}
	out.Schedule = checkin.Schedule{After: after, Jitter: jitter, Quiet: quiet, Loc: loc}
	return out
}

// Duration is a time.Duration ("20s", "1m30s") that also accepts a bare 0,
// meaning off.
type Duration time.Duration

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode && n.Value == "0" {
		*d = 0
		return nil
	}
	var td time.Duration
	if err := n.Decode(&td); err != nil {
		return err
	}
	*d = Duration(td)
	return nil
}

// checkBackgroundAfter: 0 (off) or a positive duration shorter than
// hermes_timeout, which would otherwise stop every run first.
func checkBackgroundAfter(key string, d, hermesTimeout time.Duration, fail func(string, ...any)) {
	switch {
	case d < 0:
		fail("%s must be 0 (off) or a positive duration", key)
	case d > 0 && hermesTimeout > 0 && d >= hermesTimeout:
		fail("%s (%v) must be shorter than hermes_timeout (%v), or 0 to turn it off", key, d, hermesTimeout)
	}
}

func (c *Config) validateMemory(lookupEnv func(string) (string, bool), fail func(string, ...any)) {
	m := &c.Memory
	if !m.Enabled {
		return
	}
	if !strings.HasPrefix(m.APIURL, "http://") && !strings.HasPrefix(m.APIURL, "https://") {
		fail("memory.api_url must be an http(s) URL (the Hindsight server, without /v1)")
	}
	if !bankIDRe.MatchString(m.BankID) {
		fail("memory.bank_id %q must match %s", m.BankID, bankIDRe)
	}
	if m.APIKeyEnv != "" {
		m.APIKey = resolveEnv(lookupEnv, m.APIKeyEnv, "memory.api_key_env", fail)
	}
	if m.Recall.MaxTokens < 1 {
		fail("memory.recall.max_tokens must be >= 1")
	}
	switch m.Recall.Budget {
	case "low", "mid", "high":
	default:
		fail("memory.recall.budget must be low, mid or high")
	}
	if m.Recall.Timeout < 0 {
		fail("memory.recall.timeout must be positive")
	}
	if s := *m.Recall.MinScore; s < 0 || s > 1 {
		fail("memory.recall.min_score must be between 0 and 1")
	}
	if m.Retain.Mode != RetainSummary && m.Retain.Mode != RetainTranscript {
		fail("memory.retain.mode must be %q or %q", RetainSummary, RetainTranscript)
	}
	if m.Retain.IdleMinutes < 1 {
		fail("memory.retain.idle_minutes must be >= 1")
	}
	if m.Retain.MinMessages < 1 {
		fail("memory.retain.min_messages must be >= 1")
	}
	if m.Retain.Timeout < 0 {
		fail("memory.retain.timeout must be positive")
	}
	anyRetain := m.RetainOn()
	for _, r := range c.Rooms {
		if r != nil && c.MemoryFor(r).Retain {
			anyRetain = true
		}
	}
	if anyRetain && m.Retain.Mode == RetainSummary {
		// The summary model's provider and model each default to the
		// router's, which are configured even when the router itself is off.
		sm, r := &m.Retain.Summary, &c.Router
		from := func(own, router *string, name string) string {
			if strings.TrimSpace(*own) != "" {
				return "memory.retain.summary." + name
			}
			*own = *router
			return "router." + name + " (memory.retain.summary." + name + " is unset; router.enabled may stay false)"
		}
		if modelField := from(&sm.Model, &r.Model, "model"); strings.TrimSpace(sm.Model) == "" {
			fail("memory.retain.mode summary: %s is required", modelField)
		}
		switch {
		case sm.Provider != "" && (sm.BaseURL != "" || sm.KeyEnv != ""):
			fail("memory.retain.summary.provider replaces memory.retain.summary.base_url and key_env; remove them")
		case sm.Provider != "":
			if p := c.chatProvider(sm.Provider, "memory.retain.summary.provider", fail); p != nil {
				sm.BaseURL, sm.Key = p.BaseURL, p.Key
			}
		case sm.BaseURL == "" && sm.KeyEnv == "" && r.Provider != "":
			sm.Provider = r.Provider
			field := "router.provider (memory.retain.summary.provider is unset; router.enabled may stay false)"
			if p := c.chatProvider(r.Provider, field, fail); p != nil {
				sm.BaseURL, sm.Key = p.BaseURL, p.Key
			}
		default:
			// The old inline endpoint: base_url and key_env each default to
			// the router's inline ones.
			urlField := from(&sm.BaseURL, &r.BaseURL, "base_url")
			ownKey := strings.TrimSpace(sm.KeyEnv) != ""
			keyField := from(&sm.KeyEnv, &r.KeyEnv, "key_env")
			if !isHTTPURL(sm.BaseURL) {
				fail("memory.retain.mode summary: %s must be an http(s) URL", urlField)
			}
			if !ownKey && r.Enabled {
				sm.Key = r.Key // resolved above
			} else {
				sm.Key = resolveEnv(lookupEnv, sm.KeyEnv, keyField+" (for memory.retain.mode summary)", fail)
				if !ownKey {
					r.Key = sm.Key
				}
			}
		}
	}
}

// inlineEndpointKeys names the router's and the summary model's old inline
// endpoint keys, when the file sets them, for Config.LegacyKeys.
func (c *Config) inlineEndpointKeys() []string {
	var keys []string
	if r := c.Router; r.BaseURL != "" || r.KeyEnv != "" {
		keys = append(keys, "router.base_url and key_env (now router.provider)")
	}
	if s := c.Memory.Retain.Summary; s.BaseURL != "" || s.KeyEnv != "" {
		keys = append(keys, "memory.retain.summary.base_url and key_env (now memory.retain.summary.provider)")
	}
	return keys
}

var bankIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.\-]{0,63}$`)

// PlaceholderBlurb is the blurb the example config ships with.
const PlaceholderBlurb = "One-line character description"

// MissingBlurbs returns the seated agents whose blurb is empty or still the
// example placeholder. The router tells characters apart by their blurbs.
func (c *Config) MissingBlurbs() []string {
	var keys []string
	for _, k := range c.SeatedNames() {
		if b := strings.TrimSpace(c.Agents[k].Blurb); b == "" || strings.EqualFold(b, PlaceholderBlurb) {
			keys = append(keys, k)
		}
	}
	return keys
}

func resolveEnv(lookupEnv func(string) (string, bool), name, field string, fail func(string, ...any)) string {
	if name == "" {
		fail("%s is required", field)
		return ""
	}
	v, ok := lookupEnv(name)
	if !ok || strings.TrimSpace(v) == "" {
		fail("%s: environment variable %s is not set", field, name)
		return ""
	}
	return strings.TrimSpace(v)
}

// deskRoomIDRe: a desk room's id is a path segment of the stage API.
var deskRoomIDRe = regexp.MustCompile(`^[a-z0-9-]+$`)

// checkStageListen fails unless listen is host:port with a named host: an
// empty or unspecified host (0.0.0.0, ::) would open the stage API on
// every interface.
func checkStageListen(listen string, fail func(string, ...any)) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil || port == "" {
		fail("stage.listen %q must be host:port", listen)
		return
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		fail("stage.listen %q: name the host to listen on (loopback or a tailnet address), not every interface", listen)
	}
}

func isMXID(s string) bool {
	return strings.HasPrefix(s, "@") && strings.Contains(s, ":") && !strings.ContainsAny(s, " \t")
}
