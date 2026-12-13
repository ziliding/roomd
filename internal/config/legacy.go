package config

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// The old config shape: seated agents under bots, headless Hermes agents
// under workers, the delegation settings under tasks. Parse converts it to
// the agents shape and lists the keys it converted in Config.LegacyKeys.
// It is accepted for one release.

// file is what Parse decodes: the config plus the old shape's keys.
type file struct {
	Config `yaml:",inline"`
	Legacy legacy `yaml:",inline"`
}

type legacy struct {
	Bots    map[string]*legacyBot    `yaml:"bots"`
	Workers map[string]*legacyWorker `yaml:"workers"`
	Tasks   *legacyTasks             `yaml:"tasks"`
}

type legacyBot struct {
	Display        string        `yaml:"display"`
	MXID           string        `yaml:"mxid"`
	AccessTokenEnv string        `yaml:"access_token_env"`
	RecoveryKeyEnv string        `yaml:"recovery_key_env"`
	Backend        Backend       `yaml:"backend"`
	Hermes         Hermes        `yaml:"hermes"`
	Native         *legacyNative `yaml:"native"`
	Blurb          string        `yaml:"blurb"`
}

type legacyNative struct {
	BaseURL       string        `yaml:"base_url"`
	Model         string        `yaml:"model"`
	KeyEnv        string        `yaml:"key_env"`
	PersonaFile   string        `yaml:"persona_file"`
	Temperature   *float64      `yaml:"temperature"`
	MaxTokens     int           `yaml:"max_tokens"`
	Vision        bool          `yaml:"vision"`
	History       NativeHistory `yaml:"history"`
	Workers       []string      `yaml:"workers"`
	MaxToolRounds int           `yaml:"max_tool_rounds"`
	MaxOpenTasks  int           `yaml:"max_open_tasks"`
}

type legacyWorker struct {
	Type             string        `yaml:"type"`
	Description      string        `yaml:"description"`
	BaseURL          string        `yaml:"base_url"`
	KeyEnv           string        `yaml:"key_env"`
	Model            string        `yaml:"model"`
	InstructionsFile string        `yaml:"instructions_file"`
	Timeout          time.Duration `yaml:"timeout"`
}

type legacyTasks struct {
	PollEvery         time.Duration `yaml:"poll_every"`
	ResultInlineChars int           `yaml:"result_inline_chars"`
	ResultMaxChars    int           `yaml:"result_max_chars"`
}

var (
	oldShapeKeys = []string{"bots", "workers", "tasks"}
	newShapeKeys = []string{"providers", "agents", "delegation"}
)

// checkShape refuses a config that has top-level keys of both shapes.
func checkShape(top map[string]any) error {
	var old, cur []string
	for _, k := range oldShapeKeys {
		if _, ok := top[k]; ok {
			old = append(old, k)
		}
	}
	for _, k := range newShapeKeys {
		if _, ok := top[k]; ok {
			cur = append(cur, k)
		}
	}
	if len(old) > 0 && len(cur) > 0 {
		return fmt.Errorf("the config mixes the old shape (%s) with the agents shape (%s); write it in the agents shape only (see README.md, Configuration)",
			strings.Join(old, ", "), strings.Join(cur, ", "))
	}
	return nil
}

// convert fills cfg's providers, agents and delegation from the old shape
// and records the old keys it found. It does nothing for an agents-shape
// config.
func (l legacy) convert(cfg *Config) error {
	if l.Bots == nil && l.Workers == nil && l.Tasks == nil {
		return nil
	}
	found := map[string]bool{}
	cfg.Agents = map[string]*Agent{}
	var errs []error
	for name, b := range l.Bots {
		found["bots (now agents with a seat)"] = true
		if b == nil {
			cfg.Agents[name] = nil
			continue
		}
		a := &Agent{
			Display: b.Display, Blurb: b.Blurb, Backend: b.Backend,
			Seat: &Seat{MXID: b.MXID, AccessTokenEnv: b.AccessTokenEnv, RecoveryKeyEnv: b.RecoveryKeyEnv},
		}
		if b.Hermes != (Hermes{}) || b.Backend == "" || b.Backend == BackendHermes {
			h := b.Hermes
			a.Hermes = &h
		}
		if n := b.Native; n != nil {
			// Each native bot's endpoint becomes a provider named after it.
			found["bots.*.native.base_url and key_env (now a providers entry, named by native.provider)"] = true
			if cfg.Providers == nil {
				cfg.Providers = map[string]*Provider{}
			}
			cfg.Providers[name] = &Provider{API: APIChat, BaseURL: n.BaseURL, KeyEnv: n.KeyEnv}
			if n.PersonaFile != "" {
				found["bots.*.native.persona_file (now native.prompt_file)"] = true
			}
			a.Native = &Native{
				Provider: name, Model: n.Model, PromptFile: n.PersonaFile, Temperature: n.Temperature,
				MaxTokens: n.MaxTokens, Vision: n.Vision, History: n.History, MaxToolRounds: n.MaxToolRounds,
			}
			if len(n.Workers) > 0 {
				found["bots.*.native.workers (now delegates_to, with the delegation tools)"] = true
				a.Tools = append([]string(nil), delegationSet...)
				a.DelegatesTo = n.Workers
				a.MaxOpenTasks = n.MaxOpenTasks
			}
			if n.MaxOpenTasks != 0 {
				found["bots.*.native.max_open_tasks (now agents.*.max_open_tasks)"] = true
			}
		}
		cfg.Agents[name] = a
	}
	for name, w := range l.Workers {
		found["workers (now agents without a seat)"] = true
		if _, dup := cfg.Agents[name]; dup {
			errs = append(errs, fmt.Errorf("workers.%s: a bot has the same name, and both become agents.%s", name, name))
			continue
		}
		if w == nil {
			cfg.Agents[name] = nil
			continue
		}
		if w.Type != "" && w.Type != string(BackendHermes) {
			errs = append(errs, fmt.Errorf("workers.%s.type %q must be hermes", name, w.Type))
		}
		cfg.Agents[name] = &Agent{
			Description: w.Description, Backend: BackendHermes,
			Hermes:           &Hermes{BaseURL: w.BaseURL, KeyEnv: w.KeyEnv, Model: w.Model},
			InstructionsFile: w.InstructionsFile, Timeout: w.Timeout,
		}
	}
	if t := l.Tasks; t != nil {
		found["tasks (now delegation)"] = true
		cfg.Delegation = Delegation{PollEvery: t.PollEvery, ResultInlineChars: t.ResultInlineChars, ResultMaxChars: t.ResultMaxChars}
	}
	for k := range found {
		cfg.LegacyKeys = append(cfg.LegacyKeys, k)
	}
	sort.Strings(cfg.LegacyKeys)
	return errors.Join(errs...)
}
