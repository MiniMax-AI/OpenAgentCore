package main

import (
	"flag"
	"strings"
	"testing"
)

// The fake provider runs commands with no isolation. It starts only when someone typed it
// as the flag: a value that arrives in OAC_SANDBOX_PROVIDER is refused, and so is no choice.
func TestSandboxProviderName(t *testing.T) {
	for _, c := range []struct {
		env     string
		args    []string
		want    string
		refusal string
	}{
		{env: "docker", want: "docker"},
		{env: "e2b", args: []string{"-sandbox-provider=MicroSandbox"}, want: "microsandbox"},
		{env: "fake", refusal: "OAC_SANDBOX_PROVIDER=fake is refused"},
		{env: " Fake ", refusal: "OAC_SANDBOX_PROVIDER=fake is refused"},
		{args: []string{"-sandbox-provider=fake"}, want: "fake"},
		{refusal: "is required"},
		{env: "none", refusal: "unsupported"},
	} {
		fs := flag.NewFlagSet("oac-dispatcher", flag.ContinueOnError)
		fs.String("sandbox-provider", c.env, "")
		if err := fs.Parse(c.args); err != nil {
			t.Fatal(err)
		}
		got, err := sandboxProviderName(fs)
		if c.refusal != "" {
			if err == nil || !strings.Contains(err.Error(), c.refusal) {
				t.Errorf("OAC_SANDBOX_PROVIDER=%q %v: want a refusal with %q, got %q %v", c.env, c.args, c.refusal, got, err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("OAC_SANDBOX_PROVIDER=%q %v: want %q, got %q %v", c.env, c.args, c.want, got, err)
		}
	}
}
