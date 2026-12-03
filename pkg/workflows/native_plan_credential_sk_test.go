package workflows

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestNativePlanCredentialSKMinimum(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		possible    bool
		credential  bool
	}{
		{"bare", "sk-", false, false},
		{"run15", "sk-" + strings.Repeat("a", 15), false, false},
		{"run16", "sk-" + strings.Repeat("a", 16), true, true},
		{"run17", "sk-" + strings.Repeat("a", 17), true, true},
		{"ant-total15", "sk-ant-" + strings.Repeat("a", 11), false, false},
		// The optional ant- can also be consumed by the token class itself.
		{"ant-total16", "sk-ant-" + strings.Repeat("a", 12), true, true},
		{"ant-suffix16", "sk-ant-" + strings.Repeat("a", 16), true, true},
		{"mixed-class", "sK-" + strings.Repeat("-_0aAzZ9", 2), true, true},
		{"interrupted", "sk-" + strings.Repeat("a", 15) + "!", false, false},
		{"later-sk", "sk-short!sK-" + strings.Repeat("a", 16), true, true},
		{"overlap15", "sk-" + strings.Repeat("sk-", 5), false, false},
		{"overlap16", "sk-" + strings.Repeat("sk-", 5) + "x", true, true},
		{"later-other-prefix", "sk-short\x00github_pat_tiny", true, false},
		{"later-other-token", "sk-short\nghp_" + strings.Repeat("a", 16), true, true},
		{"unicode-fold-prefix", "ſK-" + strings.Repeat("a", 16), true, true},
		{"unicode-fold-token", "sk-" + strings.Repeat("a", 15) + "K", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, prefix := range []string{"", "x", "ss\x00\n"} {
				value := prefix + tc.value
				if got := nativePlanCredentialPossiblePrefix(value); got != tc.possible {
					t.Fatalf("possible = %v, want %v", got, tc.possible)
				}
				if got := credentialPrefixOriginalPredicate(value); got != tc.credential {
					t.Fatalf("frozen predicate = %v, want %v", got, tc.credential)
				}
				if got := nativePlanCredentialMaterial(value); got != tc.credential {
					t.Fatalf("predicate = %v, want %v", got, tc.credential)
				}
			}
		})
	}
}

func TestNativePlanCredentialSKASCIIClass(t *testing.T) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-"
	for octet := 0; octet < 128; octet++ {
		for position := 0; position < 16; position++ {
			value := []byte("sK-" + strings.Repeat("a", 16))
			value[3+position] = byte(octet)
			want := strings.ContainsRune(alphabet, rune(octet))
			if got := nativePlanCredentialPossiblePrefix(string(value)); got != want {
				t.Fatalf("ASCII %02x at %d: possible = %v, want %v", octet, position, got, want)
			}
			if got := credentialPrefixOriginalPredicate(string(value)); got != want {
				t.Fatalf("ASCII %02x at %d: frozen predicate = %v, want %v", octet, position, got, want)
			}
			if got := nativePlanCredentialMaterial(string(value)); got != want {
				t.Fatalf("ASCII %02x at %d: predicate = %v, want %v", octet, position, got, want)
			}
		}
	}
}

func TestNativePlanCredentialSKScanContinues(t *testing.T) {
	short := "sk-" + strings.Repeat("a", 15) + "!"
	for _, later := range []string{"sk-" + strings.Repeat("a", 16), "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "-----BEGIN ", "bearer"} {
		for _, gap := range []string{"", "\x00", "\n", "!sk-!"} {
			value := short + gap + later
			if !nativePlanCredentialPossiblePrefix(value) {
				t.Fatal("short sk- hid a later possible prefix")
			}
			if got, want := nativePlanCredentialMaterial(value), credentialPrefixOriginalPredicate(value); got != want {
				t.Fatalf("later-prefix predicate = %v, want %v", got, want)
			}
		}
	}
	for _, boundary := range []string{"é", "中", "ſ", "K", "\xff", "\xc0\xaf", "\xed\xa0\x80", "\xf4\x90\x80\x80"} {
		for i := 0; i <= len(short); i++ {
			value := short[:i] + boundary + short[i:]
			if !nativePlanCredentialPossiblePrefix(value) {
				t.Fatal("short sk- hid non-ASCII or malformed UTF-8")
			}
			if got, want := nativePlanCredentialMaterial(value), credentialPrefixOriginalPredicate(value); got != want {
				t.Fatalf("non-ASCII predicate = %v, want %v", got, want)
			}
		}
	}
	for octet := 128; octet <= 255; octet++ {
		for i := 0; i <= len(short); i++ {
			value := short[:i] + string([]byte{byte(octet)}) + short[i:]
			if !nativePlanCredentialPossiblePrefix(value) {
				t.Fatalf("short sk- hid byte %02x at %d", octet, i)
			}
			if got, want := nativePlanCredentialMaterial(value), credentialPrefixOriginalPredicate(value); got != want {
				t.Fatalf("byte %02x at %d: predicate = %v, want %v", octet, i, got, want)
			}
		}
	}
}

func TestNativePlanCredentialSKCaptureBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		credential  bool
	}{
		{"task-report", "task-report", false},
		{"task-specific", "task-specific", false},
		{"run15", "sk-" + strings.Repeat("a", 15), false},
		{"run16", "sk-" + strings.Repeat("a", 16), true},
		{"ant-total15", "sk-ant-" + strings.Repeat("a", 11), false},
		{"ant-total16", "sk-ant-" + strings.Repeat("a", 12), true},
		{"mixed-class", "sK-" + strings.Repeat("-_0aAzZ9", 2), true},
	} {
		for _, location := range []string{"source-path", "source-data", "input-key", "input-value"} {
			t.Run(fmt.Sprintf("%s/%s", tc.name, location), func(t *testing.T) {
				if got := credentialPrefixOriginalPredicate(tc.value); got != tc.credential {
					t.Fatal("fixture differs from frozen credential predicate")
				}
				sources := []NativePlanSource{{Classification: "nonsecret", Input: AssetInput{Path: "workflow.yml", Mode: 0644, Data: []byte("jobs: {}\n")}}}
				selection := NativePlanSelection{Classification: "nonsecret", Inputs: map[string]any{}}
				wantErr := "input_identity_unverified"
				switch location {
				case "source-path":
					sources[0].Input.Path = tc.value + ".yml"
					wantErr = "source_identity_unverified"
				case "source-data":
					sources[0].Input.Data = []byte(tc.value)
					wantErr = "source_identity_unverified"
				case "input-key":
					selection.Inputs[tc.value] = "ordinary"
				case "input-value":
					selection.Inputs["nested"] = []any{map[string]any{"value": tc.value}}
				}
				capture, err := CaptureNativePlan(t.Context(), sources, selection)
				if tc.credential {
					if capture != nil || err == nil || err.Error() != wantErr {
						t.Fatal("credential capture rejection changed", capture, err)
					}
					return
				}
				if err != nil || capture == nil {
					t.Fatal("short fragment capture rejected", err)
				}
			})
		}
	}
}

// These full-predicate and Capture fixtures run unchanged on the merged prefix
// baseline and this candidate. Existing prefix benchmarks remain independent.
func credentialSKBenchmarkFixtures() []struct{ name, value string } {
	return []struct{ name, value string }{
		{"task-report", "task-report"},
		{"task-specific", "task-specific"},
		{"sk-run15", "sk-" + strings.Repeat("a", 15)},
		{"ordinary-sk-text", strings.Repeat("Review the task-report and task-specific changes.\n", 256)},
		{"overlap-negative", strings.Repeat("sk-"+strings.Repeat("sk-", 5)+"!\n", 256)},
		{"sk-positive", strings.Repeat("Review changes.\n", 256) + "sk-" + strings.Repeat("a", 16)},
		{"ant-min-positive", "sk-ant-" + strings.Repeat("a", 12)},
		{"other-family", "github_pat_" + strings.Repeat("a", 16)},
		{"non-ascii-short-sk", strings.Repeat("task-report\n", 256) + "é"},
		{"invalid-utf8-short-sk", strings.Repeat("task-specific\n", 256) + "\xff"},
	}
}

func BenchmarkNativePlanCredentialSKPredicate(b *testing.B) {
	for _, fixture := range credentialSKBenchmarkFixtures() {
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

func BenchmarkNativePlanCredentialSKCapture(b *testing.B) {
	for _, fixture := range credentialSKBenchmarkFixtures() {
		b.Run(fixture.name, func(b *testing.B) {
			sources := []NativePlanSource{{Classification: "nonsecret", Input: AssetInput{Path: "workflow.yml", Data: []byte(fixture.value)}}}
			selection := NativePlanSelection{Classification: "nonsecret", Inputs: map[string]any{"task": "Review the supplied changes."}}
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
					b.Fatal("capture failed", err)
				}
			}
		})
	}
}
