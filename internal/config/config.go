// Package config loads roomd's YAML config into typed structs and validates
// it at startup. Secrets are never in the file: it names environment
// variables, and Load resolves them so a missing secret fails fast.
package config

import (
	"bytes"
	"errors"
	"fmt"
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

// Hermes is how roomd reaches one bot's Hermes profile.
type Hermes struct {
	// BaseURL selects the profile: e.g. http://127.0.0.1:8642/p/ada-group
	// (multiplexed gateway) or http://127.0.0.1:8651 (one port per profile).
	BaseURL string `yaml:"base_url"`
	KeyEnv  string `yaml:"key_env"`
	// Model is optional; when empty the request omits it and the profile's
	// default is used. It is NOT a profile selector.
	Model string `yaml:"model"`

	Key string `yaml:"-"` // resolved from KeyEnv
}

// Bot is one character: a Matrix account roomd posts as, plus the backend
// that writes its replies (a Hermes profile, or a model roomd calls itself).
type Bot struct {
	Key            string `yaml:"-"` // map key, e.g. "ada"
	Display        string `yaml:"display"`
	MXID           string `yaml:"mxid"`
	AccessTokenEnv string `yaml:"access_token_env"`
	// RecoveryKeyEnv (optional, needs encryption.enabled) names the env var
	// holding the account's recovery key; roomd reads the self-signing key
	// from secret storage with it to cross-sign its own device.
	RecoveryKeyEnv string  `yaml:"recovery_key_env"`
	Backend        Backend `yaml:"backend"` // default hermes
	Hermes         Hermes  `yaml:"hermes"`  // backend hermes only
	Native         *Native `yaml:"native"`  // backend native only
	Blurb          string  `yaml:"blurb"`

	AccessToken string `yaml:"-"` // resolved from AccessTokenEnv
	RecoveryKey string `yaml:"-"` // resolved from RecoveryKeyEnv when set
}

// Backend is what writes a bot's replies.
type Backend string

const (
	// BackendHermes runs each turn on the bot's Hermes profile.
	BackendHermes Backend = "hermes"
	// BackendNative calls an OpenAI-compatible model directly; roomd builds
	// the prompt and keeps the session history (internal/native).
	BackendNative Backend = "native"
)

// Native is how roomd reaches the model of a bot with backend native.
type Native struct {
	BaseURL     string   `yaml:"base_url"` // OpenAI-compatible, including /v1
	Model       string   `yaml:"model"`
	KeyEnv      string   `yaml:"key_env"`
	PersonaFile string   `yaml:"persona_file"` // relative to the config file
	Temperature *float64 `yaml:"temperature"`  // omitted from the request when unset
	MaxTokens   int      `yaml:"max_tokens"`   // omitted from the request when 0
	// Vision attaches images to the model call. Without it a run with images
	// is refused, and the orchestrator retries it with the images as notes.
	Vision  bool          `yaml:"vision"`
	History NativeHistory `yaml:"history"`
	// Workers are the names (keys of the top-level workers block) this bot
	// may delegate to. Empty: the bot gets no tools and only chats.
	Workers []string `yaml:"workers"`
	// MaxToolRounds is the most model calls one run makes, tool rounds
	// included. MaxOpenTasks is the most tasks the bot may have running at
	// once, across rooms and workers.
	MaxToolRounds int `yaml:"max_tool_rounds"`
	MaxOpenTasks  int `yaml:"max_open_tasks"`

	Key     string `yaml:"-"` // resolved from KeyEnv
	Persona string `yaml:"-"` // contents of PersonaFile, read by Load
}

// NativeHistory bounds a native session's stored history. When a session
// reaches MaxMessages, the oldest messages are dropped down to DropTo in
// one step, cutting at a user message.
type NativeHistory struct {
	MaxMessages int `yaml:"max_messages"`
	DropTo      int `yaml:"drop_to"`
}

// Worker is a helper that native bots hand work to: a Hermes profile with
// tools and skills and no persona.
type Worker struct {
	Name string `yaml:"-"`    // map key, e.g. "general"
	Type string `yaml:"type"` // hermes, the only type
	// Description is what a bot's model reads to choose this worker: one
	// line saying what it is for.
	Description string `yaml:"description"`
	BaseURL     string `yaml:"base_url"` // the Hermes profile, e.g. http://127.0.0.1:8642/p/worker
	KeyEnv      string `yaml:"key_env"`
	Model       string `yaml:"model"` // optional, as for a Hermes bot
	// InstructionsFile is sent as the run's instructions (relative to the
	// config file).
	InstructionsFile string        `yaml:"instructions_file"`
	Timeout          time.Duration `yaml:"timeout"` // then the run is stopped and the task fails

	Key          string `yaml:"-"` // resolved from KeyEnv
	Instructions string `yaml:"-"` // contents of InstructionsFile, read by Load
}

// WorkerHermes is the worker type that runs on a Hermes profile.
const WorkerHermes = "hermes"

// Tasks configures delegated tasks, for every worker.
type Tasks struct {
	PollEvery time.Duration `yaml:"poll_every"` // how often a running task's run is read
	// ResultInlineChars is the most result text a task notice carries;
	// ResultMaxChars the most get_delegate_result returns.
	ResultInlineChars int `yaml:"result_inline_chars"`
	ResultMaxChars    int `yaml:"result_max_chars"`
}

// Router configures the optional LLM turn router (phase 2). With Enabled
// false (or the block absent) roomd uses the deterministic turn rules alone
// and nothing here is validated.
type Router struct {
	Enabled bool `yaml:"enabled"`
	// BaseURL is an OpenAI-style base that already includes /v1 (e.g.
	// https://api.venice.ai/api/v1); roomd appends /chat/completions.
	BaseURL string        `yaml:"base_url"`
	Model   string        `yaml:"model"`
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

	Key string `yaml:"-"` // resolved from KeyEnv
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
	// Summary is the model that writes summary-mode notes. Each field left
	// empty takes the router's (router.base_url, router.model,
	// router.key_env), so configs without this block keep working.
	Summary SummaryModel `yaml:"summary"`
}

// SummaryModel is an OpenAI-compatible chat model. After Load it holds the
// effective values (router defaults filled in) and the resolved Key.
type SummaryModel struct {
	BaseURL string `yaml:"base_url"` // includes /v1
	Model   string `yaml:"model"`
	KeyEnv  string `yaml:"key_env"`

	Key string `yaml:"-"` // resolved from the effective key_env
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
	ID          string   `yaml:"id"`
	Name        string   `yaml:"name"`     // a label for logs; optional
	Bots        []string `yaml:"bots"`     // the cast: bot keys taking part (default: all bots)
	Notifier    string   `yaml:"notifier"` // the bot that posts roomd's notices here (default: the first cast bot)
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

// RoomsOf returns the ids of the rooms bot is in, in config order.
func (c *Config) RoomsOf(bot string) []string {
	var ids []string
	for _, r := range c.Rooms {
		if slices.Contains(r.Bots, bot) {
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
	MediaDirs []string        `yaml:"media_dirs"`
	Bots      map[string]*Bot `yaml:"bots"`
	Router    Router          `yaml:"router"`
	Memory    Memory          `yaml:"memory"`
	// Workers are the helpers native bots delegate to, by name.
	Workers    map[string]*Worker `yaml:"workers"`
	Tasks      Tasks              `yaml:"tasks"`
	CheckIn    CheckIn            `yaml:"check_in"`
	Encryption Encryption         `yaml:"encryption"`
	Tracing    Tracing            `yaml:"tracing"`
}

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
	DefaultMaxOpenTasks      = 3

	DefaultWorkerTimeout     = 30 * time.Minute
	DefaultTaskPollEvery     = 5 * time.Second
	DefaultResultInlineChars = 4000
	DefaultResultMaxChars    = 8000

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

var (
	botKeyRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,31}$`)
	// workerNameRe: the model writes worker names in tool calls.
	workerNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
)

// Load reads, defaults, resolves env secrets and validates the config at path.
// Relative paths (state_db, encryption.store_dir, rules and persona files)
// resolve against the config's directory.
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
	for _, key := range cfg.BotKeys() {
		n := cfg.Bots[key].Native
		if n == nil {
			continue
		}
		if !filepath.IsAbs(n.PersonaFile) {
			n.PersonaFile = filepath.Join(dir, n.PersonaFile)
		}
		raw, err := os.ReadFile(n.PersonaFile)
		if err != nil {
			errs = append(errs, fmt.Errorf("bots.%s.native.persona_file: %w", key, err))
			continue
		}
		if n.Persona = strings.TrimSpace(string(raw)); n.Persona == "" {
			errs = append(errs, fmt.Errorf("bots.%s.native.persona_file %s is empty", key, n.PersonaFile))
		}
	}
	for _, name := range cfg.WorkerNames() {
		wk := cfg.Workers[name]
		if !filepath.IsAbs(wk.InstructionsFile) {
			wk.InstructionsFile = filepath.Join(dir, wk.InstructionsFile)
		}
		raw, err := os.ReadFile(wk.InstructionsFile)
		if err != nil {
			errs = append(errs, fmt.Errorf("workers.%s.instructions_file: %w", name, err))
			continue
		}
		if wk.Instructions = strings.TrimSpace(string(raw)); wk.Instructions == "" {
			errs = append(errs, fmt.Errorf("workers.%s.instructions_file %s is empty", name, wk.InstructionsFile))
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

func isHTTPURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

// validate checks a native block; n is nil when the block is missing.
func (n *Native) validate(where string, workers map[string]*Worker, lookupEnv func(string) (string, bool), fail func(string, ...any)) {
	if n == nil {
		fail("%s is required with backend native", where)
		return
	}
	if !isHTTPURL(n.BaseURL) {
		fail("%s.base_url must be an http(s) URL", where)
	}
	if strings.TrimSpace(n.Model) == "" {
		fail("%s.model is required", where)
	}
	if strings.TrimSpace(n.PersonaFile) == "" {
		fail("%s.persona_file is required", where)
	}
	if n.MaxTokens < 0 {
		fail("%s.max_tokens must be >= 0", where)
	}
	if n.Temperature != nil && (*n.Temperature < 0 || *n.Temperature > 2) {
		fail("%s.temperature must be between 0 and 2", where)
	}
	if h := n.History; h.MaxMessages < 2 || h.DropTo < 1 || h.DropTo >= h.MaxMessages {
		fail("%s.history: need 1 <= drop_to < max_messages (got drop_to %d, max_messages %d)", where, h.DropTo, h.MaxMessages)
	}
	if n.MaxToolRounds < 2 {
		fail("%s.max_tool_rounds must be at least 2 (a tool call and the reply after it)", where)
	}
	if n.MaxOpenTasks < 1 {
		fail("%s.max_open_tasks must be at least 1", where)
	}
	seen := map[string]bool{}
	for _, name := range n.Workers {
		if seen[name] {
			fail("%s.workers lists %q twice", where, name)
		}
		seen[name] = true
		if _, ok := workers[name]; !ok {
			fail("%s.workers: %q is not defined under workers", where, name)
		}
	}
	n.Key = resolveEnv(lookupEnv, n.KeyEnv, where+".key_env", fail)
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
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return nil, err
	}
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
	for _, b := range c.Bots {
		if b == nil {
			continue
		}
		if b.Backend == "" {
			b.Backend = BackendHermes
		}
		if n := b.Native; n != nil {
			if n.History.MaxMessages == 0 {
				n.History.MaxMessages = DefaultNativeMaxMessages
			}
			if n.History.DropTo == 0 {
				n.History.DropTo = DefaultNativeDropTo
			}
			if n.MaxToolRounds == 0 {
				n.MaxToolRounds = DefaultMaxToolRounds
			}
			if n.MaxOpenTasks == 0 {
				n.MaxOpenTasks = DefaultMaxOpenTasks
			}
		}
	}
	for _, wk := range c.Workers {
		if wk == nil {
			continue
		}
		if wk.Type == "" {
			wk.Type = WorkerHermes
		}
		if wk.Timeout == 0 {
			wk.Timeout = DefaultWorkerTimeout
		}
	}
	if c.Tasks.PollEvery == 0 {
		c.Tasks.PollEvery = DefaultTaskPollEvery
	}
	if c.Tasks.ResultInlineChars == 0 {
		c.Tasks.ResultInlineChars = DefaultResultInlineChars
	}
	if c.Tasks.ResultMaxChars == 0 {
		c.Tasks.ResultMaxChars = DefaultResultMaxChars
	}
	for _, r := range c.Rooms {
		if r == nil {
			continue
		}
		if len(r.Bots) == 0 {
			r.Bots = c.BotKeys()
		} else {
			sort.Strings(r.Bots) // stable order, like the top-level bots
		}
		if r.MaxBotTurns == 0 {
			r.MaxBotTurns = DefaultMaxBotTurns
		}
		if r.BackgroundAfter == nil {
			d := Duration(DefaultBackgroundAfter)
			r.BackgroundAfter = &d
		}
		if r.Notifier == "" {
			r.Notifier = keyList(r.Bots).first()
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

// BotKeys returns bot keys sorted, so iteration (system prompts, roster) is stable.
func (c *Config) BotKeys() keyList {
	keys := make(keyList, 0, len(c.Bots))
	for k := range c.Bots {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

type keyList []string

func (k keyList) first() string {
	if len(k) == 0 {
		return ""
	}
	return k[0]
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
		// Room IDs are "!opaque:server" before room version 12 and "!<hash>"
		// (no server part) from v12 on; aliases ("#…") are not resolved.
		if len(r) < 2 || r[0] != '!' || strings.ContainsAny(r, " \t\n") {
			fail("room %q is not a room id (copy it from Room settings → Advanced; aliases are not resolved)", r)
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
	if len(c.Bots) == 0 {
		fail("bots must define at least one bot")
	}

	names := map[string]string{strings.ToLower(c.UserDisplay): "user_display"}
	mxids := map[string]string{c.User: "user"}
	for _, key := range c.BotKeys() {
		b := c.Bots[key]
		if b == nil {
			fail("bots.%s is empty", key)
			continue
		}
		b.Key = key
		if !botKeyRe.MatchString(key) {
			fail("bot key %q must match %s (it is part of the Hermes session id)", key, botKeyRe)
		}
		if strings.TrimSpace(b.Display) == "" {
			fail("bots.%s.display is required", key)
		} else if prev, dup := names[strings.ToLower(b.Display)]; dup {
			fail("bots.%s.display %q collides with %s", key, b.Display, prev)
		} else {
			names[strings.ToLower(b.Display)] = "bots." + key
		}
		if !isMXID(b.MXID) {
			fail("bots.%s.mxid %q is not a Matrix user id", key, b.MXID)
		} else if prev, dup := mxids[b.MXID]; dup {
			fail("bots.%s.mxid %q collides with %s", key, b.MXID, prev)
		} else {
			mxids[b.MXID] = "bots." + key
		}
		b.AccessToken = resolveEnv(lookupEnv, b.AccessTokenEnv, "bots."+key+".access_token_env", fail)
		if b.RecoveryKeyEnv != "" {
			if !c.Encryption.Enabled {
				fail("bots.%s.recovery_key_env needs encryption.enabled", key)
			} else {
				b.RecoveryKey = resolveEnv(lookupEnv, b.RecoveryKeyEnv, "bots."+key+".recovery_key_env", fail)
			}
		}
		switch b.Backend {
		case BackendHermes:
			if b.Native != nil {
				fail("bots.%s: a native block needs backend: native", key)
			}
			if !isHTTPURL(b.Hermes.BaseURL) {
				fail("bots.%s.hermes.base_url must be an http(s) URL", key)
			}
			b.Hermes.Key = resolveEnv(lookupEnv, b.Hermes.KeyEnv, "bots."+key+".hermes.key_env", fail)
		case BackendNative:
			if b.Hermes != (Hermes{}) {
				fail("bots.%s: backend native takes a native block, not a hermes block", key)
			}
			b.Native.validate("bots."+key+".native", c.Workers, lookupEnv, fail)
		default:
			fail("bots.%s.backend %q must be hermes or native", key, b.Backend)
		}
	}
	c.validateWorkers(lookupEnv, fail)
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
	c.validateCheckIn(fail)
	if c.Router.Enabled {
		if !strings.HasPrefix(c.Router.BaseURL, "http://") && !strings.HasPrefix(c.Router.BaseURL, "https://") {
			fail("router.base_url must be an http(s) URL")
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
		c.Router.Key = resolveEnv(lookupEnv, c.Router.KeyEnv, "router.key_env", fail)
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
			if _, ok := c.Bots[b]; !ok {
				fail("%s: bots: %q is not a bot key", where, b)
			}
			if inCast[b] {
				fail("%s: bots: %q listed twice", where, b)
			}
			inCast[b] = true
		}
		if _, ok := c.Bots[r.Notifier]; !ok {
			fail("%s: notifier %q is not a bot key", where, r.Notifier)
		} else if !inCast[r.Notifier] {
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

// WorkerNames returns the worker names, sorted.
func (c *Config) WorkerNames() []string {
	names := make([]string, 0, len(c.Workers))
	for n := range c.Workers {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func (c *Config) validateWorkers(lookupEnv func(string) (string, bool), fail func(string, ...any)) {
	for _, name := range c.WorkerNames() {
		wk := c.Workers[name]
		where := "workers." + name
		if wk == nil {
			fail("%s is empty", where)
			continue
		}
		wk.Name = name
		if !workerNameRe.MatchString(name) {
			fail("worker name %q must match %s (the model writes it in tool calls)", name, workerNameRe)
		}
		if wk.Type != WorkerHermes {
			fail("%s.type %q must be %s", where, wk.Type, WorkerHermes)
		}
		if strings.TrimSpace(wk.Description) == "" {
			fail("%s.description is required (the model reads it to choose a worker)", where)
		}
		if !isHTTPURL(wk.BaseURL) {
			fail("%s.base_url must be an http(s) URL", where)
		}
		if strings.TrimSpace(wk.InstructionsFile) == "" {
			fail("%s.instructions_file is required", where)
		}
		if wk.Timeout < 0 {
			fail("%s.timeout must be positive", where)
		}
		wk.Key = resolveEnv(lookupEnv, wk.KeyEnv, where+".key_env", fail)
	}
	t := c.Tasks
	if t.PollEvery < 0 {
		fail("tasks.poll_every must be positive")
	}
	if t.ResultInlineChars < 1 || t.ResultMaxChars < t.ResultInlineChars {
		fail("tasks: need 1 <= result_inline_chars <= result_max_chars (got %d and %d)", t.ResultInlineChars, t.ResultMaxChars)
	}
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
		// The summary model defaults, field by field, to the router's, which
		// is configured even when the router itself is off.
		sm, r := &m.Retain.Summary, &c.Router
		from := func(own, router *string, name string) string {
			if strings.TrimSpace(*own) != "" {
				return "memory.retain.summary." + name
			}
			*own = *router
			return "router." + name + " (memory.retain.summary." + name + " is unset; router.enabled may stay false)"
		}
		urlField, modelField := from(&sm.BaseURL, &r.BaseURL, "base_url"), from(&sm.Model, &r.Model, "model")
		ownKey := strings.TrimSpace(sm.KeyEnv) != ""
		keyField := from(&sm.KeyEnv, &r.KeyEnv, "key_env")
		if !strings.HasPrefix(sm.BaseURL, "http://") && !strings.HasPrefix(sm.BaseURL, "https://") {
			fail("memory.retain.mode summary: %s must be an http(s) URL", urlField)
		}
		if strings.TrimSpace(sm.Model) == "" {
			fail("memory.retain.mode summary: %s is required", modelField)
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

var bankIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.\-]{0,63}$`)

// PlaceholderBlurb is the blurb the example config ships with.
const PlaceholderBlurb = "One-line character description"

// MissingBlurbs returns the bot keys whose blurb is empty or still the
// example placeholder. The router tells characters apart by their blurbs.
func (c *Config) MissingBlurbs() []string {
	var keys []string
	for _, k := range c.BotKeys() {
		if b := strings.TrimSpace(c.Bots[k].Blurb); b == "" || strings.EqualFold(b, PlaceholderBlurb) {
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

func isMXID(s string) bool {
	return strings.HasPrefix(s, "@") && strings.Contains(s, ":") && !strings.ContainsAny(s, " \t")
}
