package config

import (
	"slices"
	"sort"
	"strings"
	"time"
)

// API is the request shape a provider speaks.
type API string

const (
	// APIChat is POST {base_url}/chat/completions, OpenAI-compatible.
	APIChat API = "chat"
	// APIResponses is POST {base_url}/responses, the Responses API as Codex
	// CLI sends it.
	APIResponses API = "responses"
)

// AuthChatGPT signs in with a ChatGPT account, kept in token_file, instead
// of an API key.
const AuthChatGPT = "chatgpt"

// DefaultChatGPTBaseURL is base_url for a provider with auth: chatgpt: the
// ChatGPT backend Codex CLI talks to.
const DefaultChatGPTBaseURL = "https://chatgpt.com/backend-api/codex"

// Provider is one named model endpoint that native agents call.
type Provider struct {
	Name    string `yaml:"-"`   // map key
	API     API    `yaml:"api"` // default chat
	BaseURL string `yaml:"base_url"`
	KeyEnv  string `yaml:"key_env"`
	// Auth chatgpt signs in with the ChatGPT account whose OAuth tokens
	// TokenFile holds (relative to the config file): the auth.json that
	// codex login writes. roomd refreshes the tokens and writes the file
	// back; it is the one secret roomd reads from a file, since a refresh
	// token changes when used.
	Auth      string `yaml:"auth"`
	TokenFile string `yaml:"token_file"`

	Key string `yaml:"-"` // resolved from KeyEnv
}

// Backend is what runs an agent's model.
type Backend string

const (
	// BackendHermes runs each turn on the agent's Hermes profile.
	BackendHermes Backend = "hermes"
	// BackendNative calls the model through a provider; roomd builds the
	// prompt and keeps the session history (internal/native).
	BackendNative Backend = "native"
)

// Seat is an agent's Matrix account. An agent with a seat takes part in
// the rooms whose bots list names it.
type Seat struct {
	MXID           string `yaml:"mxid"`
	AccessTokenEnv string `yaml:"access_token_env"`
	// RecoveryKeyEnv (optional, needs encryption.enabled) names the env var
	// holding the account's recovery key; roomd reads the self-signing key
	// from secret storage with it to cross-sign its own device.
	RecoveryKeyEnv string `yaml:"recovery_key_env"`

	AccessToken string `yaml:"-"` // resolved from AccessTokenEnv
	RecoveryKey string `yaml:"-"` // resolved from RecoveryKeyEnv when set
}

// Agent is one model-driven participant: a backend, a model, a prompt and
// tools, with a seat (it is in rooms) or without one (headless: it only
// runs tasks other agents delegate to it).
type Agent struct {
	Name    string `yaml:"-"` // map key, e.g. "eve"
	Display string `yaml:"display"`
	// Blurb is what the router and the other seated agents read about this
	// one. Description is what a delegating agent's model reads to choose it.
	Blurb       string  `yaml:"blurb"`
	Description string  `yaml:"description"`
	Seat        *Seat   `yaml:"seat"`
	Backend     Backend `yaml:"backend"` // default hermes
	Native      *Native `yaml:"native"`  // backend native only
	Hermes      *Hermes `yaml:"hermes"`  // backend hermes only

	// Tools are the roomd tools a native agent is offered; DelegatesTo the
	// agents its delegate and ask calls may name. MaxOpenTasks is the most
	// tasks it may have running at once, across rooms and targets.
	Tools        []string `yaml:"tools"`
	DelegatesTo  []string `yaml:"delegates_to"`
	MaxOpenTasks int      `yaml:"max_open_tasks"`

	// InstructionsFile is sent as the instructions of each task this agent
	// runs (relative to the config file). Timeout ends such a task's run.
	// Both are for agents tasks run on: every headless agent, and a seated
	// agent some delegates_to names.
	InstructionsFile string        `yaml:"instructions_file"`
	Timeout          time.Duration `yaml:"timeout"`

	// Exec is the argv prefix every command tool call (read, write, edit,
	// bash) runs through (roomd appends sh -c <script>); Workdir, an
	// absolute path where that command runs, is where each call starts.
	// OutputMaxChars is the most output a workspace tool result carries
	// (default DefaultOutputMaxChars).
	Exec           []string `yaml:"exec"`
	Workdir        string   `yaml:"workdir"`
	OutputMaxChars int      `yaml:"output_max_chars"`

	Instructions string `yaml:"-"` // contents of InstructionsFile, read by Load
}

// Seated reports whether the agent has a Matrix seat.
func (a *Agent) Seated() bool { return a.Seat != nil }

// Has reports whether tool is in the agent's tools.
func (a *Agent) Has(tool string) bool { return slices.Contains(a.Tools, tool) }

func (a *Agent) delegates() bool { return a.Has(ToolDelegate) || a.Has(ToolAsk) }

// WorkspaceTools returns the agent's workspace tools (read, write, edit,
// bash, fetch, search), in the order its tools list them.
func (a *Agent) WorkspaceTools() []string {
	var ws []string
	for _, t := range a.Tools {
		if slices.Contains(workspaceTools, t) {
			ws = append(ws, t)
		}
	}
	return ws
}

func (a *Agent) workspace() bool { return len(a.WorkspaceTools()) > 0 }

// commands returns the agent's command tools (read, write, edit, bash).
func (a *Agent) commands() []string {
	var cs []string
	for _, t := range a.Tools {
		if slices.Contains(commandTools, t) {
			cs = append(cs, t)
		}
	}
	return cs
}

// Native is how roomd runs an agent with backend native.
type Native struct {
	Provider    string    `yaml:"provider"` // a key of providers
	Model       string    `yaml:"model"`
	Fallback    *Fallback `yaml:"fallback"`    // optional
	PromptFile  string    `yaml:"prompt_file"` // relative to the config file
	Temperature *float64  `yaml:"temperature"` // omitted from the request when unset
	MaxTokens   int       `yaml:"max_tokens"`  // omitted from the request when 0
	// Vision attaches images to the model call. Without it a run with images
	// is refused, and the orchestrator retries it with the images as notes.
	Vision  bool          `yaml:"vision"`
	History NativeHistory `yaml:"history"`
	// MaxToolRounds is the most model calls one run makes, tool rounds
	// included.
	MaxToolRounds int `yaml:"max_tool_rounds"`

	Prompt string    `yaml:"-"` // contents of PromptFile, read by Load
	P      *Provider `yaml:"-"` // the provider Provider names, set by validation
}

// Fallback is the provider and model a model call goes to once when the
// primary fails with a rate limit (HTTP 429) or an authentication error.
// The fallback has no fallback of its own.
type Fallback struct {
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`

	P *Provider `yaml:"-"` // the provider Provider names, set by validation
}

// NativeHistory bounds a native session's stored history. When a session
// reaches MaxMessages, the oldest messages are dropped down to DropTo in
// one step, cutting at a user message.
type NativeHistory struct {
	MaxMessages int `yaml:"max_messages"`
	DropTo      int `yaml:"drop_to"`
}

// Hermes is how roomd reaches an agent's Hermes profile.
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

// Delegation configures delegated tasks, for every agent.
type Delegation struct {
	PollEvery time.Duration `yaml:"poll_every"` // how often a running task's run is read
	// ResultInlineChars is the most result text a task notice carries;
	// ResultMaxChars the most get_delegate_result returns.
	ResultInlineChars int `yaml:"result_inline_chars"`
	ResultMaxChars    int `yaml:"result_max_chars"`
	// MaxDepth is the most agents in one chain of delegate and ask calls,
	// the first included: a call whose agent would be deeper is refused in
	// the tool result.
	MaxDepth int `yaml:"max_depth"`
}

// Tool names.
const (
	ToolDelegate  = "delegate"
	ToolGetResult = "get_delegate_result"
	ToolCancel    = "cancel_delegate"
	ToolAsk       = "ask"
	ToolRead      = "read"
	ToolWrite     = "write"
	ToolEdit      = "edit"
	ToolBash      = "bash"
	ToolFetch     = "fetch"
	ToolSearch    = "search"
)

var (
	knownTools     = []string{ToolDelegate, ToolGetResult, ToolCancel, ToolAsk, ToolRead, ToolWrite, ToolEdit, ToolBash, ToolFetch, ToolSearch}
	workspaceTools = []string{ToolRead, ToolWrite, ToolEdit, ToolBash, ToolFetch, ToolSearch}
	// commandTools are the workspace tools that run a command through exec.
	commandTools  = []string{ToolRead, ToolWrite, ToolEdit, ToolBash}
	delegationSet = []string{ToolDelegate, ToolGetResult, ToolCancel}
	// DelegationTools are the tools that hand work to other agents or
	// follow it.
	DelegationTools = []string{ToolDelegate, ToolAsk, ToolGetResult, ToolCancel}
)

// AgentNames returns every agent name, sorted.
func (c *Config) AgentNames() []string {
	names := make([]string, 0, len(c.Agents))
	for n := range c.Agents {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// SeatedNames returns the names of the agents with a seat, sorted, so
// iteration (system prompts, roster) is stable.
func (c *Config) SeatedNames() []string {
	var names []string
	for _, n := range c.AgentNames() {
		if a := c.Agents[n]; a != nil && a.Seated() {
			names = append(names, n)
		}
	}
	return names
}

// TaskAgentNames returns the names of the agents tasks run on, sorted:
// every headless agent, and every seated agent some delegates_to names.
func (c *Config) TaskAgentNames() []string {
	targets := c.delegationTargets()
	var names []string
	for _, n := range c.AgentNames() {
		if a := c.Agents[n]; a != nil && (!a.Seated() || targets[n]) {
			names = append(names, n)
		}
	}
	return names
}

// delegationTargets returns the agents named in some delegates_to.
func (c *Config) delegationTargets() map[string]bool {
	targets := map[string]bool{}
	for _, a := range c.Agents {
		if a == nil {
			continue
		}
		for _, t := range a.DelegatesTo {
			targets[t] = true
		}
	}
	return targets
}

// HeadlessNames returns the names of the agents without a seat, sorted.
func (c *Config) HeadlessNames() []string {
	var names []string
	for _, n := range c.AgentNames() {
		if a := c.Agents[n]; a != nil && !a.Seated() {
			names = append(names, n)
		}
	}
	return names
}

func (c *Config) applyAgentDefaults() {
	for _, p := range c.Providers {
		if p == nil {
			continue
		}
		if p.API == "" {
			p.API = APIChat
		}
		if p.Auth == AuthChatGPT && p.BaseURL == "" {
			p.BaseURL = DefaultChatGPTBaseURL
		}
	}
	targets := c.delegationTargets()
	for name, a := range c.Agents {
		if a == nil {
			continue
		}
		if a.Backend == "" {
			a.Backend = BackendHermes
		}
		if a.OutputMaxChars == 0 && a.workspace() {
			a.OutputMaxChars = DefaultOutputMaxChars
		}
		if a.MaxOpenTasks == 0 && a.delegates() {
			a.MaxOpenTasks = DefaultMaxOpenTasks
		}
		if a.Timeout == 0 && (!a.Seated() || targets[name]) {
			a.Timeout = DefaultAgentTimeout
		}
		if n := a.Native; n != nil {
			if n.History.MaxMessages == 0 {
				n.History.MaxMessages = DefaultNativeMaxMessages
			}
			if n.History.DropTo == 0 {
				n.History.DropTo = DefaultNativeDropTo
			}
			if n.MaxToolRounds == 0 {
				n.MaxToolRounds = DefaultMaxToolRounds
				if !a.Seated() {
					n.MaxToolRounds = DefaultHeadlessMaxToolRounds
				}
			}
		}
	}
	d := &c.Delegation
	if d.PollEvery == 0 {
		d.PollEvery = DefaultTaskPollEvery
	}
	if d.ResultInlineChars == 0 {
		d.ResultInlineChars = DefaultResultInlineChars
	}
	if d.ResultMaxChars == 0 {
		d.ResultMaxChars = DefaultResultMaxChars
	}
	if d.MaxDepth == 0 {
		d.MaxDepth = DefaultMaxDepth
	}
}

// checkSeated reports whether name is a seated agent, and fails under where
// when it is not.
func (c *Config) checkSeated(where, name string, fail func(string, ...any)) bool {
	a, ok := c.Agents[name]
	switch {
	case !ok || a == nil:
		fail("%s: %q is not an agent", where, name)
	case !a.Seated():
		fail("%s: %q has no seat (an agent in a room needs agents.%s.seat)", where, name, name)
	default:
		return true
	}
	return false
}

func (c *Config) validateAgents(lookupEnv func(string) (string, bool), fail func(string, ...any)) {
	c.validateProviders(lookupEnv, fail)
	if len(c.SeatedNames()) == 0 {
		fail("agents must define at least one agent with a seat")
	}
	names := map[string]string{strings.ToLower(c.UserDisplay): "user_display"}
	mxids := map[string]string{c.User: "user"}
	targets := c.delegationTargets()
	for _, name := range c.AgentNames() {
		a := c.Agents[name]
		where := "agents." + name
		if a == nil {
			fail("%s is empty", where)
			continue
		}
		a.Name = name
		if !agentNameRe.MatchString(name) {
			fail("agent name %q must match %s (models write agent names in tool calls)", name, agentNameRe)
		}
		if s := a.Seat; s != nil {
			if strings.TrimSpace(a.Display) == "" {
				fail("%s.display is required with a seat", where)
			} else if prev, dup := names[strings.ToLower(a.Display)]; dup {
				fail("%s.display %q collides with %s", where, a.Display, prev)
			} else {
				names[strings.ToLower(a.Display)] = where
			}
			if !isMXID(s.MXID) {
				fail("%s.seat.mxid %q is not a Matrix user id", where, s.MXID)
			} else if prev, dup := mxids[s.MXID]; dup {
				fail("%s.seat.mxid %q collides with %s", where, s.MXID, prev)
			} else {
				mxids[s.MXID] = where
			}
			s.AccessToken = resolveEnv(lookupEnv, s.AccessTokenEnv, where+".seat.access_token_env", fail)
			if s.RecoveryKeyEnv != "" {
				if !c.Encryption.Enabled {
					fail("%s.seat.recovery_key_env needs encryption.enabled", where)
				} else {
					s.RecoveryKey = resolveEnv(lookupEnv, s.RecoveryKeyEnv, where+".seat.recovery_key_env", fail)
				}
			}
			if !targets[name] && (a.InstructionsFile != "" || a.Timeout != 0) {
				fail("%s: instructions_file and timeout on a seated agent are for the tasks other agents delegate to it; no delegates_to names %s", where, name)
			}
		} else if strings.TrimSpace(a.InstructionsFile) == "" {
			fail("%s.instructions_file is required for an agent without a seat", where)
		}
		if a.Timeout < 0 {
			fail("%s.timeout must be positive", where)
		}
		switch a.Backend {
		case BackendHermes:
			if a.Native != nil {
				fail("%s: a native block needs backend: native", where)
			}
			if len(a.Tools) > 0 || len(a.DelegatesTo) > 0 || a.MaxOpenTasks != 0 {
				fail("%s: a hermes agent has no tools, delegates_to or max_open_tasks (Hermes runs its own tools)", where)
			}
			if h := a.Hermes; h == nil {
				fail("%s.hermes is required with backend hermes", where)
			} else {
				if !isHTTPURL(h.BaseURL) {
					fail("%s.hermes.base_url must be an http(s) URL", where)
				}
				h.Key = resolveEnv(lookupEnv, h.KeyEnv, where+".hermes.key_env", fail)
			}
		case BackendNative:
			if a.Hermes != nil {
				fail("%s: backend native takes a native block, not a hermes block", where)
			}
			c.validateNative(where+".native", a.Native, fail)
		default:
			fail("%s.backend %q must be hermes or native", where, a.Backend)
		}
		c.validateTools(where, a, fail)
	}
	for _, t := range c.AgentNames() {
		a := c.Agents[t]
		if !targets[t] || a == nil {
			continue
		}
		if strings.TrimSpace(a.Description) == "" {
			fail("agents.%s.description is required (agents that delegate to it read it to choose it)", t)
		}
		if a.Seated() {
			// A Hermes profile keeps one memory for all its sessions, so its
			// room self would read the task work; roomd keeps a native
			// agent's task sessions apart.
			if a.Backend != BackendNative {
				fail("agents.%s: a seated agent that others delegate to needs backend: native (a Hermes profile shares its memory between its room and its tasks)", t)
			}
			if strings.TrimSpace(a.InstructionsFile) == "" {
				fail("agents.%s.instructions_file is required for a seated agent that others delegate to (it replaces the room's rules in a task run)", t)
			}
		}
	}
	c.validateSearch(lookupEnv, fail)
	if cycle := c.delegationCycle(); cycle != nil {
		fail("delegates_to forms a cycle: %s", strings.Join(cycle, " → "))
	}
	d := c.Delegation
	if d.PollEvery < 0 {
		fail("delegation.poll_every must be positive")
	}
	if d.ResultInlineChars < 1 || d.ResultMaxChars < d.ResultInlineChars {
		fail("delegation: need 1 <= result_inline_chars <= result_max_chars (got %d and %d)", d.ResultInlineChars, d.ResultMaxChars)
	}
	if d.MaxDepth < 2 {
		fail("delegation.max_depth must be at least 2 (the agent that delegates and the one that works)")
	}
}

// validateSearch checks the search block when an agent lists search, and
// resolves its provider or key.
func (c *Config) validateSearch(lookupEnv func(string) (string, bool), fail func(string, ...any)) {
	used := false
	for _, a := range c.Agents {
		if a != nil && a.Has(ToolSearch) {
			used = true
		}
	}
	if !used {
		return
	}
	s := &c.Search
	if s.API == "" {
		s.API = SearchChatGPT
	}
	switch s.API {
	case SearchChatGPT:
		if s.BaseURL != "" || s.KeyEnv != "" {
			fail("search: base_url and key_env are for api: brave; api: chatgpt uses provider and model")
		}
		if s.Model == "" {
			fail("search.model is required with api: chatgpt")
		}
		p, ok := c.Providers[s.Provider]
		switch {
		case s.Provider == "":
			fail("search.provider is required with api: chatgpt (a provider with api: responses)")
		case !ok || p == nil:
			fail("search.provider %q is not defined under providers", s.Provider)
		case p.API != APIResponses:
			fail("search.provider %q must use api: responses (the hosted web_search tool is a Responses API tool)", s.Provider)
		default:
			s.P = p
		}
	case SearchBrave:
		if s.Provider != "" || s.Model != "" {
			fail("search: provider and model are for api: chatgpt; api: brave uses key_env")
		}
		if s.BaseURL == "" {
			s.BaseURL = DefaultBraveBaseURL
		}
		if !isHTTPURL(s.BaseURL) {
			fail("search.base_url must be an http(s) URL")
		}
		s.Key = resolveEnv(lookupEnv, s.KeyEnv, "search.key_env", fail)
	default:
		fail("search.api %q must be %s or %s", s.API, SearchChatGPT, SearchBrave)
	}
}

// chatProvider returns the provider that field names, failing when it is
// not defined or does not use the chat API (the router and the summary
// model call /chat/completions).
func (c *Config) chatProvider(name, field string, fail func(string, ...any)) *Provider {
	p := c.Providers[name]
	if p == nil {
		fail("%s %q is not defined under providers", field, name)
		return nil
	}
	if p.API != APIChat {
		fail("%s %q must use api: chat", field, name)
		return nil
	}
	return p
}

func (c *Config) validateProviders(lookupEnv func(string) (string, bool), fail func(string, ...any)) {
	names := make([]string, 0, len(c.Providers))
	for n := range c.Providers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		p := c.Providers[name]
		where := "providers." + name
		if p == nil {
			fail("%s is empty", where)
			continue
		}
		p.Name = name
		switch p.API {
		case APIChat, APIResponses:
		default:
			fail("%s.api %q must be chat or responses", where, p.API)
		}
		switch p.Auth {
		case "":
			if p.TokenFile != "" {
				fail("%s.token_file needs auth: %s", where, AuthChatGPT)
			}
		case AuthChatGPT:
			if p.API != APIResponses {
				fail("%s: auth: %s needs api: responses", where, AuthChatGPT)
			}
			if p.TokenFile == "" {
				fail("%s: auth: %s needs token_file", where, AuthChatGPT)
			}
		default:
			fail("%s.auth %q must be %s or left out", where, p.Auth, AuthChatGPT)
		}
		if !isHTTPURL(p.BaseURL) {
			fail("%s.base_url must be an http(s) URL", where)
		}
		if p.TokenFile != "" {
			if p.KeyEnv != "" {
				fail("%s: a provider with token_file has no key_env", where)
			}
			continue
		}
		p.Key = resolveEnv(lookupEnv, p.KeyEnv, where+".key_env", fail)
	}
}

// validateNative checks a native block; n is nil when the block is missing.
func (c *Config) validateNative(where string, n *Native, fail func(string, ...any)) {
	if n == nil {
		fail("%s is required with backend native", where)
		return
	}
	if p, ok := c.Providers[n.Provider]; !ok || p == nil {
		fail("%s.provider %q is not defined under providers", where, n.Provider)
	} else {
		n.P = p
	}
	if strings.TrimSpace(n.Model) == "" {
		fail("%s.model is required", where)
	}
	if fb := n.Fallback; fb != nil {
		if p, ok := c.Providers[fb.Provider]; !ok || p == nil {
			fail("%s.fallback.provider %q is not defined under providers", where, fb.Provider)
		} else {
			fb.P = p
		}
		if strings.TrimSpace(fb.Model) == "" {
			fail("%s.fallback.model is required", where)
		}
		if fb.Provider == n.Provider && fb.Model == n.Model {
			fail("%s.fallback names the agent's own provider and model; a fallback is another provider or model", where)
		}
	}
	if strings.TrimSpace(n.PromptFile) == "" {
		fail("%s.prompt_file is required", where)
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
}

// validateTools checks an agent's tools, delegates_to, exec and workdir.
func (c *Config) validateTools(where string, a *Agent, fail func(string, ...any)) {
	seen := map[string]bool{}
	for _, t := range a.Tools {
		if !slices.Contains(knownTools, t) {
			fail("%s.tools: %q is not a tool (known: %s)", where, t, strings.Join(knownTools, ", "))
		}
		if seen[t] {
			fail("%s.tools lists %q twice", where, t)
		}
		seen[t] = true
	}
	if a.Has(ToolDelegate) && !a.Seated() {
		fail("%s.tools: delegate needs a seat (a headless agent has no later turn to receive the notice)", where)
	}
	if (a.Has(ToolGetResult) || a.Has(ToolCancel)) && !a.delegates() {
		fail("%s.tools: %s and %s need delegate or ask", where, ToolGetResult, ToolCancel)
	}
	if a.Has(ToolDelegate) && a.Seated() && (!a.Has(ToolGetResult) || !a.Has(ToolCancel)) {
		fail("%s.tools: a seated agent with delegate also lists %s and %s (roomd offers the three together)", where, ToolGetResult, ToolCancel)
	}
	if cs := a.commands(); len(cs) > 0 {
		if len(a.Exec) == 0 {
			fail("%s.tools: %s need exec (every command tool runs through it, never as roomd's own user)", where, strings.Join(cs, ", "))
		} else if strings.TrimSpace(a.Exec[0]) == "" {
			fail("%s.exec: the first element is the program to run and cannot be empty", where)
		}
		if a.Workdir != "" && !strings.HasPrefix(a.Workdir, "/") {
			fail("%s.workdir %q must be an absolute path (it is a path where exec runs the command, not relative to the config file)", where, a.Workdir)
		}
	} else if len(a.Exec) > 0 || a.Workdir != "" {
		fail("%s: exec and workdir are for the command tools (read, write, edit, bash)", where)
	}
	if a.workspace() {
		if a.OutputMaxChars < 1000 {
			fail("%s.output_max_chars must be at least 1000", where)
		}
	} else if a.OutputMaxChars != 0 {
		fail("%s: output_max_chars is for the workspace tools (read, write, edit, bash, fetch, search)", where)
	}
	if a.Has(ToolSearch) && c.Search == (Search{}) {
		fail("%s.tools: search needs the top-level search block", where)
	}
	if a.MaxOpenTasks < 0 {
		fail("%s.max_open_tasks must be at least 1", where)
	} else if a.MaxOpenTasks > 0 && !a.delegates() {
		fail("%s.max_open_tasks needs delegate or ask", where)
	}
	if len(a.DelegatesTo) == 0 && a.delegates() {
		fail("%s.delegates_to is required with delegate or ask", where)
	}
	if len(a.DelegatesTo) > 0 && !a.delegates() {
		fail("%s.delegates_to needs delegate or ask in tools", where)
	}
	listed := map[string]bool{}
	for _, t := range a.DelegatesTo {
		if listed[t] {
			fail("%s.delegates_to lists %q twice", where, t)
		}
		listed[t] = true
		if _, ok := c.Agents[t]; !ok {
			fail("%s.delegates_to: %q is not defined under agents", where, t)
		}
	}
}

// delegationCycle returns the agents of one cycle in the delegates_to
// graph, the first repeated at the end, or nil when there is none.
func (c *Config) delegationCycle() []string {
	const (
		unseen = iota
		onPath
		done
	)
	state := map[string]int{}
	var path []string
	var visit func(n string) []string
	visit = func(n string) []string {
		state[n] = onPath
		path = append(path, n)
		if a := c.Agents[n]; a != nil {
			for _, t := range a.DelegatesTo {
				if _, ok := c.Agents[t]; !ok {
					continue
				}
				switch state[t] {
				case onPath:
					i := slices.Index(path, t)
					return append(slices.Clone(path[i:]), t)
				case unseen:
					if cyc := visit(t); cyc != nil {
						return cyc
					}
				}
			}
		}
		path = path[:len(path)-1]
		state[n] = done
		return nil
	}
	for _, n := range c.AgentNames() {
		if state[n] == unseen {
			if cyc := visit(n); cyc != nil {
				return cyc
			}
		}
	}
	return nil
}
