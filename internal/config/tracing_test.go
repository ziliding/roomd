package config

import (
	"strings"
	"testing"
)

func TestTracing(t *testing.T) {
	base := threeBots + "rooms: [\"!a:example.com\"]\n"
	c, err := Parse([]byte(base), env(threeEnv))
	if err != nil {
		t.Fatal(err)
	}
	if c.Tracing.Enabled {
		t.Fatal("tracing is on without a tracing block")
	}

	keyed := map[string]string{"PHOENIX_KEY": "k"}
	for k, v := range threeEnv {
		keyed[k] = v
	}
	c, err = Parse([]byte(base+"tracing: {enabled: true, endpoint: \"http://phoenix:6006\", api_key_env: PHOENIX_KEY}\n"), env(keyed))
	if err != nil {
		t.Fatal(err)
	}
	if c.Tracing.Project != DefaultTracingProject || c.Tracing.APIKey != "k" {
		t.Fatalf("tracing %+v", c.Tracing)
	}

	for _, tt := range []struct{ name, block, wantErr string }{
		{"no endpoint", "{enabled: true}", "tracing.endpoint"},
		{"bad endpoint", "{enabled: true, endpoint: phoenix:6006}", "tracing.endpoint"},
		{"missing key", "{enabled: true, endpoint: \"http://p\", api_key_env: NOPE}", "NOPE is not set"},
		{"unknown key", "{enabled: true, endpoint: \"http://p\", url: x}", "url"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(base+"tracing: "+tt.block+"\n"), env(threeEnv))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err %v, want it to mention %q", err, tt.wantErr)
			}
		})
	}
	// Off: nothing is checked.
	if _, err := Parse([]byte(base+"tracing: {enabled: false, endpoint: nonsense}\n"), env(threeEnv)); err != nil {
		t.Fatal(err)
	}
}
