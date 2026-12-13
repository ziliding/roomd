package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// agentsBase is an agents-shape config: a seated Hermes agent, a seated
// native agent that delegates, and a headless Hermes agent.
const agentsBase = `
homeserver: http://127.0.0.1:8008
user: "@alex:example.com"
rooms: ["!abc:example.com"]
providers:
  main: {base_url: "https://api.example.com/v1", key_env: K_MAIN}
agents:
  ada:
    display: Ada
    seat: {mxid: "@ada:example.com", access_token_env: T_ADA}
    hermes: {base_url: "http://127.0.0.1:8642/p/ada", key_env: K_ADA}
  eve:
    display: Eve
    seat: {mxid: "@eve:example.com", access_token_env: T_EVE}
    backend: native
    native: {provider: main, model: flash, prompt_file: personas/eve.md}
    tools: [delegate, get_delegate_result, cancel_delegate]
    delegates_to: [general]
  general:
    description: Looks things up.
    backend: hermes
    hermes: {base_url: "http://127.0.0.1:8642/p/worker", key_env: K_WORKER}
    instructions_file: rules/worker.md
`

var agentsEnv = map[string]string{"K_MAIN": "km", "T_ADA": "ta", "K_ADA": "ka", "T_EVE": "te", "K_WORKER": "kw"}

func TestAgentsShape(t *testing.T) {
	c, err := Parse([]byte(agentsBase), env(agentsEnv))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.SeatedNames(), []string{"ada", "eve"}) || !slices.Equal(c.HeadlessNames(), []string{"general"}) {
		t.Fatalf("seated %v headless %v", c.SeatedNames(), c.HeadlessNames())
	}
	if len(c.LegacyKeys) != 0 {
		t.Fatalf("legacy keys %q for an agents-shape config", c.LegacyKeys)
	}
	if !slices.Equal(c.Rooms[0].Bots, []string{"ada", "eve"}) {
		t.Fatalf("default cast %v, want the seated agents", c.Rooms[0].Bots)
	}
	ada, eve, gen := c.Agents["ada"], c.Agents["eve"], c.Agents["general"]
	if ada.Backend != BackendHermes || ada.Seat.AccessToken != "ta" || ada.Hermes.Key != "ka" || ada.Timeout != 0 || ada.MaxOpenTasks != 0 {
		t.Fatalf("ada %+v", ada)
	}
	if eve.Native.P != c.Providers["main"] || eve.Native.P.Key != "km" || eve.Native.P.API != APIChat || eve.MaxOpenTasks != DefaultMaxOpenTasks ||
		eve.Native.MaxToolRounds != DefaultMaxToolRounds {
		t.Fatalf("eve %+v native %+v", eve, eve.Native)
	}
	if gen.Seated() || gen.Hermes.Key != "kw" || gen.Timeout != DefaultAgentTimeout || gen.Name != "general" {
		t.Fatalf("general %+v", gen)
	}
	if c.Delegation.MaxDepth != DefaultMaxDepth {
		t.Fatalf("delegation %+v", c.Delegation)
	}
}

// ask is allowed on a seated agent, alone or beside delegate, and on a
// headless native agent, which may then ask other headless agents.
func TestAgentsAcceptAsk(t *testing.T) {
	yaml := strings.Replace(agentsBase, "    tools: [delegate, get_delegate_result, cancel_delegate]\n",
		"    tools: [delegate, ask, get_delegate_result, cancel_delegate]\n", 1)
	yaml = strings.Replace(yaml, "    backend: hermes\n    hermes: {base_url: \"http://127.0.0.1:8642/p/worker\", key_env: K_WORKER}\n",
		"    backend: native\n    native: {provider: main, model: m, prompt_file: p.md}\n    tools: [ask, read]\n    exec: [env]\n    delegates_to: [lookup]\n", 1)
	yaml += `  lookup:
    description: Looks up one fact.
    hermes: {base_url: "http://127.0.0.1:8642/p/lookup", key_env: K_WORKER}
    instructions_file: rules/worker.md
`
	c, err := Parse([]byte(yaml), env(agentsEnv))
	if err != nil {
		t.Fatal(err)
	}
	if gen := c.Agents["general"]; !gen.Has(ToolAsk) || gen.MaxOpenTasks != DefaultMaxOpenTasks || !slices.Equal(gen.DelegatesTo, []string{"lookup"}) {
		t.Fatalf("general %+v", gen)
	}
}

// Each validation rule of docs/design/agents.md, and each feature of a
// later phase, has a config that fails with an error naming it.
func TestAgentsRejects(t *testing.T) {
	r := func(old, new string) string {
		if !strings.Contains(agentsBase, old) {
			t.Fatalf("fixture has no %q", old)
		}
		return strings.Replace(agentsBase, old, new, 1)
	}
	const eveTools = "    tools: [delegate, get_delegate_result, cancel_delegate]\n"
	const eveTargets = "    delegates_to: [general]\n"
	const genHermes = "    backend: hermes\n    hermes: {base_url: \"http://127.0.0.1:8642/p/worker\", key_env: K_WORKER}\n"
	tests := []struct{ name, yaml, wantErr string }{
		// names, seats and descriptions
		{"bad agent name", r("  general:", "  General:"), `agent name "General" must match`},
		{"headless agent in a room", r(`rooms: ["!abc:example.com"]`, `rooms: [{id: "!abc:example.com", bots: [ada, general]}]`),
			`bots: "general" has no seat`},
		{"headless notifier", r(`rooms: ["!abc:example.com"]`, `rooms: [{id: "!abc:example.com", notifier: general}]`), `notifier: "general" has no seat`},
		{"seat without display", r("    display: Ada\n", ""), "agents.ada.display is required with a seat"},
		{"bad mxid", r(`"@ada:example.com"`, "ada"), "agents.ada.seat.mxid"},
		{"no seated agent", strings.Replace(r(`    seat: {mxid: "@ada:example.com", access_token_env: T_ADA}`, "    instructions_file: rules/x.md"),
			`    seat: {mxid: "@eve:example.com", access_token_env: T_EVE}`, "", 1), "at least one agent with a seat"},
		{"target without description", r("    description: Looks things up.\n", ""), "agents.general.description is required"},
		{"headless without instructions", r("    instructions_file: rules/worker.md\n", ""), "agents.general.instructions_file is required"},
		// tools and delegates_to
		{"unknown tool", r(eveTools, "    tools: [delegate, get_delegate_result, cancel_delegate, fly]\n"), `tools: "fly" is not a tool`},
		{"tool twice", r(eveTools, "    tools: [delegate, get_delegate_result, cancel_delegate, delegate]\n"), `tools lists "delegate" twice`},
		{"delegate without a seat", r(genHermes, "    tools: [delegate]\n    delegates_to: [ada]\n"+genHermes), "delegate needs a seat"},
		{"get result without delegate", r(eveTools+eveTargets, "    tools: [get_delegate_result]\n"), "get_delegate_result and cancel_delegate need delegate or ask"},
		{"delegate alone", r(eveTools, "    tools: [delegate]\n"), "also lists get_delegate_result and cancel_delegate"},
		{"delegate without targets", r(eveTargets, ""), "delegates_to is required with delegate or ask"},
		{"targets without delegate", r(eveTools, ""), "delegates_to needs delegate or ask"},
		{"undefined target", r(eveTargets, "    delegates_to: [general, nobody]\n"), `delegates_to: "nobody" is not defined`},
		{"target twice", r(eveTargets, "    delegates_to: [general, general]\n"), `delegates_to lists "general" twice`},
		{"max_open_tasks without delegate", r("    display: Ada\n", "    display: Ada\n    max_open_tasks: 2\n"), "max_open_tasks"},
		{"cycle", r(eveTargets, "    delegates_to: [general, eve]\n"), "delegates_to forms a cycle: eve → eve"},
		// backends
		{"hermes agent with tools", r(genHermes, genHermes+"    tools: [get_delegate_result]\n"), "a hermes agent has no tools"},
		{"hermes agent with delegates_to", r(genHermes, genHermes+"    delegates_to: [ada]\n"), "a hermes agent has no tools, delegates_to"},
		{"hermes agent with native block", r(genHermes, genHermes+"    native: {provider: main, model: m, prompt_file: p.md}\n"), "a native block needs backend: native"},
		{"native agent with hermes block", r("    backend: native\n", "    backend: native\n    hermes: {base_url: http://x, key_env: K_ADA}\n"), "not a hermes block"},
		{"hermes agent without block", r(genHermes, "    backend: hermes\n"), "agents.general.hermes is required"},
		{"unknown backend", r("    backend: native\n", "    backend: pi\n"), `backend "pi" must be hermes or native`},
		{"workspace tool without exec", r(eveTools, "    tools: [delegate, get_delegate_result, cancel_delegate, bash]\n"), "bash need exec"},
		{"exec without workspace tools", r(eveTargets, eveTargets+"    exec: [env]\n"), "exec, workdir and output_max_chars are for the workspace tools"},
		{"workdir without workspace tools", r(eveTargets, eveTargets+"    workdir: /work\n"), "exec, workdir and output_max_chars are for the workspace tools"},
		{"relative workdir", r(eveTools, "    tools: [delegate, get_delegate_result, cancel_delegate, bash]\n    exec: [env]\n    workdir: work\n"),
			`workdir "work" must be an absolute path`},
		{"empty exec program", r(eveTools, "    tools: [delegate, get_delegate_result, cancel_delegate, bash]\n    exec: [\"\"]\n"), "the first element is the program"},
		{"tiny output_max_chars", r(eveTools, "    tools: [delegate, get_delegate_result, cancel_delegate, bash]\n    exec: [env]\n    output_max_chars: 10\n"),
			"output_max_chars must be at least 1000"},
		// providers
		{"undefined provider", r("provider: main", "provider: other"), `native.provider "other" is not defined`},
		{"provider without key", r(", key_env: K_MAIN}", "}"), "providers.main.key_env is required"},
		{"provider bad url", r(`base_url: "https://api.example.com/v1"`, "base_url: api"), "providers.main.base_url"},
		{"unknown api", r("  main: {", "  main: {api: grpc, "), `providers.main.api "grpc"`},
		{"chatgpt auth on chat api", r("  main: {", "  main: {auth: chatgpt, token_file: t.json, "), "auth: chatgpt needs api: responses"},
		{"chatgpt auth without token file", r("  main: {", "  main: {api: responses, auth: chatgpt, "), "auth: chatgpt needs token_file"},
		{"token file with key env", r("  main: {", "  main: {api: responses, auth: chatgpt, token_file: t.json, "), "a provider with token_file has no key_env"},
		{"token file without auth", r("  main: {", "  main: {token_file: t.json, "), "token_file needs auth: chatgpt"},
		{"fallback to undefined provider", r("prompt_file: personas/eve.md}", "prompt_file: personas/eve.md, fallback: {provider: other, model: m}}"),
			`fallback.provider "other" is not defined`},
		{"fallback without model", r("prompt_file: personas/eve.md}", "prompt_file: personas/eve.md, fallback: {provider: main}}"), "fallback.model is required"},
		// delegation
		{"max depth 1", agentsBase + "delegation: {max_depth: 1}\n", "delegation.max_depth must be at least 2"},
		{"inline over max", agentsBase + "delegation: {result_inline_chars: 9000}\n", "result_inline_chars <= result_max_chars"},
		{"old tasks key in agents shape", agentsBase + "tasks: {poll_every: 2s}\n", "mixes the old shape (tasks) with the agents shape (providers, agents)"},
		{"old bots key in agents shape", agentsBase + "bots: {}\n", "mixes the old shape (bots)"},
		// later phases
		{"headless native workspace tool without exec", r(genHermes, "    backend: native\n    native: {provider: main, model: m, prompt_file: p.md}\n    tools: [read, bash]\n"),
			"agents.general.tools: read, bash need exec"},
		{"ask cycle", r(genHermes, "    backend: native\n    native: {provider: main, model: m, prompt_file: p.md}\n    tools: [ask]\n    delegates_to: [general]\n"),
			"delegates_to forms a cycle: general → general"},
		{"responses api", r("  main: {", "  main: {api: responses, "), "providers.main: api: responses arrives in phase 5"},
		{"chatgpt auth", r("  main: {base_url: \"https://api.example.com/v1\", key_env: K_MAIN}", "  main: {api: responses, auth: chatgpt, token_file: t.json}"),
			"providers.main: auth: chatgpt arrives in phase 5"},
		{"fallback", r("prompt_file: personas/eve.md}", "prompt_file: personas/eve.md, fallback: {provider: main, model: m}}"),
			"agents.eve.native.fallback: fallback arrives in phase 5"},
		// seated targets
		{"seated hermes target", strings.Replace(r(eveTargets, "    delegates_to: [ada]\n"), "    display: Ada\n",
			"    display: Ada\n    description: Ada.\n    instructions_file: rules/task.md\n", 1),
			"agents.ada: a seated agent that others delegate to needs backend: native"},
		{"seated target without instructions", strings.Replace(seatedTarget(agentsBase), "    instructions_file: rules/task.md\n", "", 1),
			"agents.ada.instructions_file is required for a seated agent that others delegate to"},
		{"instructions on a seated agent nobody delegates to", r("    display: Ada\n", "    display: Ada\n    instructions_file: rules/worker.md\n"),
			"agents.ada: instructions_file and timeout on a seated agent are for the tasks other agents delegate to it"},
		{"timeout on a seated agent nobody delegates to", r("    display: Ada\n", "    display: Ada\n    timeout: 5m\n"),
			"agents.ada: instructions_file and timeout on a seated agent are for the tasks"},
		{"negative timeout", r("    instructions_file: rules/worker.md\n", "    instructions_file: rules/worker.md\n    timeout: -1m\n"),
			"agents.general.timeout must be positive"},
		{"seated cycle", strings.Replace(seatedTarget(agentsBase), "    native: {provider: main, model: m, prompt_file: personas/ada.md}\n",
			"    native: {provider: main, model: m, prompt_file: personas/ada.md}\n    tools: [ask]\n    delegates_to: [eve]\n", 1),
			"delegates_to forms a cycle"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.yaml), env(agentsEnv))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

// A headless native agent with workspace tools loads, with the defaults
// of a headless agent; a seated agent may have workspace tools too.
func TestHeadlessNativeAgent(t *testing.T) {
	yaml := strings.Replace(agentsBase, "    backend: hermes\n    hermes: {base_url: \"http://127.0.0.1:8642/p/worker\", key_env: K_WORKER}\n",
		"    backend: native\n    native: {provider: main, model: m, prompt_file: rules/worker-prompt.md}\n"+
			"    tools: [read, write, edit, bash]\n    exec: [docker, exec, -i, roomd-sandbox]\n    workdir: /work\n", 1)
	yaml = strings.Replace(yaml, "    tools: [delegate, get_delegate_result, cancel_delegate]\n",
		"    tools: [delegate, get_delegate_result, cancel_delegate, read]\n    exec: [env]\n    output_max_chars: 4000\n", 1)
	c, err := Parse([]byte(yaml), env(agentsEnv))
	if err != nil {
		t.Fatal(err)
	}
	gen, eve := c.Agents["general"], c.Agents["eve"]
	if gen.Seated() || gen.Backend != BackendNative || gen.Native.MaxToolRounds != DefaultHeadlessMaxToolRounds ||
		gen.OutputMaxChars != DefaultOutputMaxChars || gen.Timeout != DefaultAgentTimeout || gen.Workdir != "/work" ||
		!slices.Equal(gen.WorkspaceTools(), []string{"read", "write", "edit", "bash"}) {
		t.Fatalf("general %+v native %+v", gen, gen.Native)
	}
	if eve.Native.MaxToolRounds != DefaultMaxToolRounds || eve.OutputMaxChars != 4000 || !slices.Equal(eve.WorkspaceTools(), []string{"read"}) {
		t.Fatalf("eve %+v", eve)
	}
}

// A cycle through several agents names each of them in order.
func TestDelegationCycleNamesItsAgents(t *testing.T) {
	c := &Config{Agents: map[string]*Agent{
		"a": {DelegatesTo: []string{"b"}},
		"b": {DelegatesTo: []string{"c", "x"}},
		"c": {DelegatesTo: []string{"a"}},
		"d": {DelegatesTo: []string{"a"}},
	}}
	if got := c.delegationCycle(); !slices.Equal(got, []string{"a", "b", "c", "a"}) {
		t.Fatalf("cycle %v", got)
	}
	c.Agents["c"].DelegatesTo = nil
	if got := c.delegationCycle(); got != nil {
		t.Fatalf("cycle %v in an acyclic graph", got)
	}
}

// TestRouterAndSummaryProviders checks that the router and the summary
// model take their endpoint from a provider, that the summary model's
// provider and model default to the router's, and that the old inline
// endpoints still load and are listed as legacy keys.
func TestRouterAndSummaryProviders(t *testing.T) {
	base := strings.Replace(agentsBase, "providers:\n",
		"providers:\n  cheap: {base_url: \"https://cheap.example.com/v1\", key_env: K_CHEAP}\n  big: {base_url: \"https://big.example.com/v1\", key_env: K_BIG}\n", 1)
	e := map[string]string{"K_CHEAP": "kc", "K_BIG": "kb", "K_INLINE": "ki"}
	for k, v := range agentsEnv {
		e[k] = v
	}
	const memory = "memory: {enabled: true, api_url: \"http://localhost:8888\"}\n"
	tests := []struct {
		name, yaml               string
		routerURL, routerKey     string
		sumURL, sumModel, sumKey string
		legacy                   bool
	}{
		{"router provider, summary defaults to it", "router: {enabled: true, provider: cheap, model: flash}\n" + memory,
			"https://cheap.example.com/v1", "kc", "https://cheap.example.com/v1", "flash", "kc", false},
		{"router off still lends its provider", "router: {enabled: false, provider: cheap, model: flash}\n" + memory,
			"", "", "https://cheap.example.com/v1", "flash", "kc", false},
		{"summary's own provider, router's model", "router: {enabled: true, provider: cheap, model: flash}\n" +
			"memory: {enabled: true, api_url: \"http://localhost:8888\", retain: {summary: {provider: big}}}\n",
			"https://cheap.example.com/v1", "kc", "https://big.example.com/v1", "flash", "kb", false},
		{"summary's own provider and model", "router: {enabled: true, provider: cheap, model: flash}\n" +
			"memory: {enabled: true, api_url: \"http://localhost:8888\", retain: {summary: {provider: big, model: pro}}}\n",
			"https://cheap.example.com/v1", "kc", "https://big.example.com/v1", "pro", "kb", false},
		{"old inline router", "router: {enabled: true, base_url: \"http://inline:8000/v1\", key_env: K_INLINE, model: flash}\n" + memory,
			"http://inline:8000/v1", "ki", "http://inline:8000/v1", "flash", "ki", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := Parse([]byte(base+tt.yaml), env(e))
			if err != nil {
				t.Fatal(err)
			}
			if r := c.Router; r.Enabled && (r.BaseURL != tt.routerURL || r.Key != tt.routerKey) {
				t.Fatalf("router %s %q, want %s %q", r.BaseURL, r.Key, tt.routerURL, tt.routerKey)
			}
			if s := c.Memory.Retain.Summary; s.BaseURL != tt.sumURL || s.Model != tt.sumModel || s.Key != tt.sumKey {
				t.Fatalf("summary %s %s %q, want %s %s %q", s.BaseURL, s.Model, s.Key, tt.sumURL, tt.sumModel, tt.sumKey)
			}
			if got := slices.ContainsFunc(c.LegacyKeys, func(k string) bool { return strings.HasPrefix(k, "router.") }); got != tt.legacy {
				t.Fatalf("legacy keys %q, want a router key: %v", c.LegacyKeys, tt.legacy)
			}
		})
	}

	rejects := []struct{ name, yaml, want string }{
		{"router provider undefined", "router: {enabled: true, provider: nope, model: flash}\n", `router.provider "nope" is not defined`},
		{"router provider and inline", "router: {enabled: true, provider: cheap, base_url: \"http://x/v1\", model: flash}\n", "router.provider replaces"},
		{"router without endpoint", "router: {enabled: true, model: flash}\n", "router.provider is required"},
		{"summary provider undefined", "router: {enabled: true, provider: cheap, model: flash}\n" +
			"memory: {enabled: true, api_url: \"http://localhost:8888\", retain: {summary: {provider: nope}}}\n", `memory.retain.summary.provider "nope"`},
		{"summary provider and inline", "router: {enabled: true, provider: cheap, model: flash}\n" +
			"memory: {enabled: true, api_url: \"http://localhost:8888\", retain: {summary: {provider: big, key_env: K_BIG}}}\n", "memory.retain.summary.provider replaces"},
	}
	for _, tt := range rejects {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(base+tt.yaml), env(e))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err %v, want it to mention %q", err, tt.want)
			}
		})
	}
}

// seatedTarget turns ada into a seated native agent that eve delegates to.
func seatedTarget(base string) string {
	y := strings.Replace(base, "    hermes: {base_url: \"http://127.0.0.1:8642/p/ada\", key_env: K_ADA}\n",
		"    backend: native\n    native: {provider: main, model: m, prompt_file: personas/ada.md}\n"+
			"    description: Ada knows the garden.\n    instructions_file: rules/task.md\n", 1)
	return strings.Replace(y, "    delegates_to: [general]\n", "    delegates_to: [general, ada]\n", 1)
}

// A seated native agent may be delegated to: it then needs instructions_file
// and gets the default task timeout, and is among the agents tasks run on.
func TestSeatedTarget(t *testing.T) {
	c, err := Parse([]byte(seatedTarget(agentsBase)), env(agentsEnv))
	if err != nil {
		t.Fatal(err)
	}
	ada, eve := c.Agents["ada"], c.Agents["eve"]
	if !ada.Seated() || ada.Timeout != DefaultAgentTimeout || ada.InstructionsFile != "rules/task.md" {
		t.Fatalf("ada %+v", ada)
	}
	if eve.Timeout != 0 {
		t.Fatalf("eve, which nobody delegates to, has timeout %v", eve.Timeout)
	}
	if got := c.TaskAgentNames(); !slices.Equal(got, []string{"ada", "general"}) {
		t.Fatalf("task agents %v, want ada and general", got)
	}
	y := strings.Replace(seatedTarget(agentsBase), "    instructions_file: rules/task.md\n", "    instructions_file: rules/task.md\n    timeout: 10m\n", 1)
	if c, err = Parse([]byte(y), env(agentsEnv)); err != nil {
		t.Fatal(err)
	}
	if c.Agents["ada"].Timeout != 10*time.Minute {
		t.Fatalf("ada timeout %v", c.Agents["ada"].Timeout)
	}
}
