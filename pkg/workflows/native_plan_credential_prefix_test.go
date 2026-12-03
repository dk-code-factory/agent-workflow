package workflows

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

// Freeze the pre-optimization FDDE pattern and loose gate, independently of the
// production prefix list. Pattern changes must explicitly revisit its proof.
const credentialPrefixOriginalPattern = `(?i)(sk-(?:ant-)?[a-z0-9_-]{16,}|gh[pousr]_[a-z0-9]{16,}|github_pat_[a-z0-9_]{16,}|-----BEGIN (?:RSA |EC |OPENSSH )?PRIVATE KEY-----|bearer[ \t]+[a-z0-9._~-]{12,})`

var credentialPrefixOriginalRegexp = regexp.MustCompile(credentialPrefixOriginalPattern)

func credentialPrefixOriginalPredicate(value string) bool {
	if strings.IndexFunc(value, func(r rune) bool {
		return r >= 128 || r == 's' || r == 'S' || r == 'g' || r == 'G' || r == '-' || r == 'b' || r == 'B'
	}) < 0 {
		return false
	}
	return credentialPrefixOriginalRegexp.MatchString(value)
}

func TestNativePlanCredentialPrefixPatternProof(t *testing.T) {
	if nativePlanCredential.String() != credentialPrefixOriginalPattern {
		t.Fatal("credential pattern changed: re-prove the ASCII required prefixes and sk- minimum, and update the frozen oracle")
	}
}

func TestNativePlanCredentialPrefixDifferential(t *testing.T) {
	check := func(value string) {
		t.Helper()
		if got, want := nativePlanCredentialMaterial(value), credentialPrefixOriginalPredicate(value); got != want {
			t.Fatalf("predicate differs for %q: got %v want %v", value, got, want)
		}
	}
	prefixes := []string{"sk-", "sk-ant-", "github_pat_", "bearer", "-----BEGIN ", "-----BEGIN RSA ", "-----BEGIN EC ", "-----BEGIN OPENSSH "}
	for _, kind := range "pousr" {
		prefixes = append(prefixes, "gh"+string(kind)+"_")
	}
	for _, prefix := range prefixes {
		// Exercise every ASCII case combination, including mixtures in long
		// prefixes; suffix grammar remains the frozen regexp's responsibility.
		letters := []int{}
		for i := range prefix {
			if prefix[i] >= 'a' && prefix[i] <= 'z' || prefix[i] >= 'A' && prefix[i] <= 'Z' {
				letters = append(letters, i)
			}
		}
		for bits := 0; bits < 1<<len(letters); bits++ {
			mixed := []byte(strings.ToLower(prefix))
			for j, i := range letters {
				if bits&(1<<j) != 0 {
					mixed[i] -= 'a' - 'A'
				}
			}
			check("\x00\nssgg---bb" + string(mixed) + " aB0123456789_~.-PRIVATE KEY-----\n")
		}
		value := prefix + strings.Repeat("a", 20) + "PRIVATE KEY-----"
		for offset := 0; offset <= 16; offset++ {
			check(strings.Repeat("x", offset) + value + "\x00\n")
		}
		for n := 0; n <= len(value); n++ {
			check(value[:n])
		}
		// Every byte at every insertion boundary covers ASCII separators,
		// malformed UTF-8, NUL/newlines and split or overlapping prefixes.
		for i := 0; i <= len(value); i++ {
			for octet := 0; octet <= 255; octet++ {
				check(value[:i] + string([]byte{byte(octet)}) + value[i:])
			}
		}
		for _, boundary := range []string{"\x00", "\n", "é", "中", "ſ", "K", "\xff", "\xc0\xaf", "\xed\xa0\x80", "\xf4\x90\x80\x80"} {
			check(boundary + value)
			check(value + boundary)
		}
	}
	for _, value := range []string{
		"", "ordinary string contains eligible starter characters", "sk-short", "ghx_aaaaaaaaaaaaaaaa", "github-pat_aaaaaaaaaaaaaaaa",
		"-----BEGIN\tPRIVATE KEY-----", "bear er aaaaaaaaaaaaaaaa", "bEArEr\taaaaaaaaaaaaaaaa", "bearer\\taaaaaaaaaaaaaaaa",
		"ſK-aaaaaaaaaaaaaaaa", "ſk-ant-aaaaaaaaaaaaaaaa", "ghſ_aaaaaaaaaaaaaaaa", "-----BEGIN OPENſSH PRIVATE KEY-----",
		"sssk-aaaaaaaaaaaaaaaa", "gggithub_pat_aaaaaaaaaaaaaaaa", "------BEGIN PRIVATE KEY-----", "bbearer aaaaaaaaaaaaaaaa",
		strings.Repeat("sk ghx_ github-pat_ ----BEGIN bear er\x00\n", 1024),
	} {
		check(value)
	}
	// Bounded deterministic arbitrary-byte corpus, with real tokens inserted
	// periodically so it is not dominated by unrelated random negatives.
	seed := uint64(305)
	for n := 0; n < 10000; n++ {
		value := make([]byte, n%128)
		for i := range value {
			seed ^= seed << 13
			seed ^= seed >> 7
			seed ^= seed << 17
			value[i] = byte(seed)
		}
		if n%3 == 0 {
			value = append(value, []byte(prefixes[n%len(prefixes)]+strings.Repeat("a", 20))...)
		}
		check(string(value))
	}
}

// These fixtures are shared byte-for-byte by the baseline and candidate runs.
// Capture includes ordinary classified source/selection validation, ownership
// copies and asset description, without inspection, providers or admission.
func credentialPrefixBenchmarkFixtures() []struct{ name, value string } {
	return []struct{ name, value string }{
		{"ordinary", strings.Repeat("Review the supplied changes and report substantial bugs.\n", 256)},
		{"no-starters", strings.Repeat("xxxxxxxxxxxxxxxx\n", 512)},
		{"short", "ordinary string"},
		{"prefix-heavy", strings.Repeat("sk-short ghp_tiny github_pat_small -----BEGIN fragment bearer short\n", 128)},
		{"positive", strings.Repeat("Review changes.\n", 256) + "sk-" + strings.Repeat("a", 16)},
		{"non-ascii", "é" + strings.Repeat("Review the supplied changes.\n", 256)},
		{"invalid-utf8", "\xff" + strings.Repeat("Review the supplied changes.\n", 256)},
	}
}

func BenchmarkNativePlanCredentialPrefixPredicate(b *testing.B) {
	for _, fixture := range credentialPrefixBenchmarkFixtures() {
		b.Run(fixture.name, func(b *testing.B) {
			want := credentialPrefixOriginalPredicate(fixture.value)
			b.SetBytes(int64(len(fixture.value)))
			b.ReportAllocs()
			for b.Loop() {
				if nativePlanCredentialMaterial(fixture.value) != want {
					b.Fatal("predicate changed")
				}
			}
		})
	}
}

func BenchmarkNativePlanCredentialPrefixCapture(b *testing.B) {
	for _, fixture := range credentialPrefixBenchmarkFixtures() {
		b.Run(fixture.name, func(b *testing.B) {
			sources := []NativePlanSource{{Classification: "nonsecret", Input: AssetInput{Path: "workflow.yml", Data: []byte(fixture.value)}}}
			selection := NativePlanSelection{Classification: "nonsecret", Inputs: map[string]any{"review": "Review the supplied changes."}}
			wantErr := ""
			if credentialPrefixOriginalPredicate(fixture.value) {
				wantErr = "source_identity_unverified"
			}
			b.SetBytes(int64(len(fixture.value)))
			b.ReportAllocs()
			for b.Loop() {
				capture, err := CaptureNativePlan(context.Background(), sources, selection)
				if wantErr != "" {
					if err == nil || err.Error() != wantErr || capture != nil {
						b.Fatal("capture rejection changed", err)
					}
				} else if err != nil || capture == nil {
					b.Fatal(fmt.Sprint("capture failed: ", err))
				}
			}
		})
	}
}

// Load actual checked-in source bytes before timing rather than inventing a
// workflow-shaped string. Both compared revisions use the same source files.
func BenchmarkNativePlanCredentialPrefixRepositoryCapture(b *testing.B) {
	var sources []NativePlanSource
	for _, name := range []string{"workflows/develop.yml", "workflows/develop-iteration.yml", "workflows/agents/planner.yaml", "workflows/agents/builder.yaml", "workflows/agents/review_correctness.yaml", "workflows/agents/review_security.yaml"} {
		data, err := os.ReadFile("../../" + name)
		if err != nil {
			b.Fatal(err)
		}
		sources = append(sources, NativePlanSource{Classification: "nonsecret", Input: AssetInput{Path: name, Mode: 0644, Data: data}})
	}
	selection := NativePlanSelection{Classification: "nonsecret", Inputs: map[string]any{"task": "Review the supplied changes."}}
	b.ReportAllocs()
	for b.Loop() {
		if capture, err := CaptureNativePlan(context.Background(), sources, selection); err != nil || capture == nil {
			b.Fatal("repository capture failed", err)
		}
	}
}

func TestNativePlanCredentialPrefixFallback(t *testing.T) {
	// A sk- candidate needs 16 token bytes. All other prefixes alone must still
	// reach the original regexp. In particular BEGIN requires a literal space.
	for _, prefix := range []string{"sK-" + strings.Repeat("a", 16), "ghP_", "gHO_", "GhU_", "gHs_", "ghR_", "gItHuB_pAt_", "-----bEgIn ", "bEaReR"} {
		for offset := 0; offset <= 16; offset++ {
			if !nativePlanCredentialPossiblePrefix(strings.Repeat("x", offset) + prefix) {
				t.Fatalf("possible prefix did not defer: %q", prefix)
			}
		}
	}
	for octet := 128; octet <= 255; octet++ {
		for offset := 0; offset <= 16; offset++ {
			if !nativePlanCredentialPossiblePrefix(strings.Repeat("x", offset) + string([]byte{byte(octet)}) + "tail") {
				t.Fatalf("non-ASCII byte did not defer: %x at %d", octet, offset)
			}
		}
	}
	for _, value := range []string{"ordinary string", "sk", "sK-", "sk-short", "task-report", "task-specific", "ghx_", "github_pat", "-----BEGIN\t", "beare", "--sk ghp github_pat ----BEGIN bear er"} {
		if nativePlanCredentialPossiblePrefix(value) {
			t.Fatalf("prefix-free ASCII was not skipped: %q", value)
		}
	}
}

func TestNativePlanCredentialPrefixCaptureRejections(t *testing.T) {
	tokens := []string{"sk-" + strings.Repeat("a", 16), "sK-aNt-" + strings.Repeat("a", 12), "sK-aNt-" + strings.Repeat("a", 16), "gItHuB_pAt_" + strings.Repeat("a", 16), "bEaReR " + strings.Repeat("a", 12), "ſK-" + strings.Repeat("a", 16)}
	for _, kind := range "pousr" {
		tokens = append(tokens, "gH"+string(kind)+"_"+strings.Repeat("a", 16))
	}
	for _, kind := range []string{"", "RSA ", "EC ", "OPENSSH "} {
		tokens = append(tokens, "-----bEgIn "+kind+"PRIVATE KEY-----")
	}
	for i, token := range tokens {
		for _, location := range []string{"source-path", "source-data", "input-key", "input-value"} {
			t.Run(fmt.Sprintf("%d/%s", i, location), func(t *testing.T) {
				sources := []NativePlanSource{{Classification: "nonsecret", Input: AssetInput{Path: "workflow.yml", Mode: 0644, Data: []byte("jobs: {}\n")}}}
				selection := NativePlanSelection{Classification: "nonsecret", Inputs: map[string]any{}}
				want := "input_identity_unverified"
				switch location {
				case "source-path":
					sources[0].Input.Path = "before\n" + token + "\x00after"
					want = "source_identity_unverified"
				case "source-data":
					sources[0].Input.Data = []byte("\xff\n" + token + "\x00after")
					want = "source_identity_unverified"
				case "input-key":
					selection.Inputs[token] = "ordinary"
				case "input-value":
					selection.Inputs["nested"] = []any{map[string]any{"value": "\xff\n" + token}}
				}
				if capture, err := CaptureNativePlan(t.Context(), sources, selection); capture != nil || err == nil || err.Error() != want {
					t.Fatal("credential rejection changed", capture, err)
				}
			})
		}
	}
}
