package workflows

import (
	"fmt"
	"strings"
	"testing"
)

func TestNativePlanCredentialPrefilterPreservesDetection(t *testing.T) {
	tokens := []string{
		"sk-" + strings.Repeat("a", 16),
		"SK-ANT-" + strings.Repeat("a", 16),
		"github_pat_" + strings.Repeat("a", 16),
		"bearer\t" + strings.Repeat("a", 12),
		"BEARER " + strings.Repeat("a", 12),
		"ſK-" + strings.Repeat("a", 16),
		"ſk-ant-" + strings.Repeat("a", 16),
	}
	for _, kind := range "pousr" {
		tokens = append(tokens, "gh"+string(kind)+"_"+strings.Repeat("a", 16))
	}
	for _, kind := range []string{"", "RSA ", "EC ", "OPENSSH "} {
		tokens = append(tokens, "-----BEGIN "+kind+"PRIVATE KEY-----")
	}
	for i, token := range tokens {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			for _, value := range []string{token, "prefix\n" + token + "\nsuffix", "\xff" + token, strings.Repeat("x", 4096) + token} {
				if !nativePlanCredentialMaterial(value) {
					t.Fatal("credential literal escaped detection")
				}
			}
		})
	}
	for _, value := range []string{"", strings.Repeat("x", 1<<20), "ordinary text", "\xff\xfe", "é中", "sk-short", "bearer short"} {
		if nativePlanCredentialMaterial(value) {
			t.Fatal("noncredential string rejected")
		}
	}
}

func TestNativePlanCredentialPrefilterMatchesRegexp(t *testing.T) {
	alphabet := []rune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_- \t\n.~/ſKé中")
	seed := uint64(1)
	for i := 0; i < 20000; i++ {
		var value strings.Builder
		for j := 0; j < i%96; j++ {
			seed ^= seed << 13
			seed ^= seed >> 7
			seed ^= seed << 17
			value.WriteRune(alphabet[seed%uint64(len(alphabet))])
		}
		if got, want := nativePlanCredentialMaterial(value.String()), nativePlanCredential.MatchString(value.String()); got != want {
			t.Fatalf("credential predicate differs for %q: got %v want %v", value.String(), got, want)
		}
	}
}

func FuzzNativePlanCredentialPrefilter(f *testing.F) {
	for _, value := range []string{"", "ordinary text", "\xff\xfe", "ſK-" + strings.Repeat("a", 16), "BEARER\t" + strings.Repeat("a", 12)} {
		f.Add(value)
	}
	f.Fuzz(func(t *testing.T, value string) {
		if got, want := nativePlanCredentialMaterial(value), nativePlanCredential.MatchString(value); got != want {
			t.Fatalf("credential predicate differs for %q: got %v want %v", value, got, want)
		}
	})
}

func BenchmarkNativePlanCredentialPrefilter(b *testing.B) {
	for name, value := range map[string]string{"large-ascii": strings.Repeat("x", 1<<20), "ordinary-text": strings.Repeat("Review the supplied changes.\n", 4096)} {
		b.Run(name, func(b *testing.B) {
			for name, detect := range map[string]func(string) bool{"regexp": nativePlanCredential.MatchString, "prefilter": func(value string) bool { return nativePlanCredentialMaterial(value) }} {
				b.Run(name, func(b *testing.B) {
					b.SetBytes(int64(len(value)))
					b.ReportAllocs()
					for b.Loop() {
						if detect(value) {
							b.Fatal("noncredential fixture rejected")
						}
					}
				})
			}
		})
	}
}
