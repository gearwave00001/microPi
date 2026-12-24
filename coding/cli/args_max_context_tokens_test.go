package cli

import (
	"testing"
)

func TestParseMaxContextTokensFlagAndEnv(t *testing.T) {
	parsed := parseArgs([]string{"--max-context-tokens", "64k"})
	if len(parsed.Diagnostics) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", parsed.Diagnostics)
	}
	if !parsed.maxContextTokensSet || parsed.MaxContextTokens != 64000 {
		t.Fatalf("got (%d, set=%v), want (64000, true)", parsed.MaxContextTokens, parsed.maxContextTokensSet)
	}

	parsedEq := parseArgs([]string{"--max-context-tokens=200000"})
	if len(parsedEq.Diagnostics) != 0 || !parsedEq.maxContextTokensSet || parsedEq.MaxContextTokens != 200000 {
		t.Fatalf("--max-context-tokens=200000 got (%d, set=%v, diag=%+v)", parsedEq.MaxContextTokens, parsedEq.maxContextTokensSet, parsedEq.Diagnostics)
	}

	parsedZero := parseArgs([]string{"--max-context-tokens", "0"})
	if len(parsedZero.Diagnostics) != 0 || !parsedZero.maxContextTokensSet || parsedZero.MaxContextTokens != 0 {
		t.Fatalf("--max-context-tokens 0 got (%d, set=%v, diag=%+v)", parsedZero.MaxContextTokens, parsedZero.maxContextTokensSet, parsedZero.Diagnostics)
	}

	parsedBad := parseArgs([]string{"--max-context-tokens", "bogus"})
	if len(parsedBad.Diagnostics) == 0 {
		t.Fatalf("expected error diagnostic for invalid --max-context-tokens value")
	}

	t.Setenv("MICROPI_MAX_CONTEXT_TOKENS", "96k")
	val, ok, diag := resolveMaxContextTokens(Args{})
	if diag != nil || !ok || val != 96000 {
		t.Fatalf("resolveMaxContextTokens(env=96k) = (%d, %v, %+v), want (96000, true, nil)", val, ok, diag)
	}
}
