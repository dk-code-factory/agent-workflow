package workflows

import (
	"encoding/json"
	"strings"
	"testing"
)

// Literal pre-delimiter predicate and recursive walk from parent7f7.
func credentialDelimiterOriginalPossible(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] >= 128 {
			return true
		}
		rest := value[i:]
		switch value[i] | 0x20 {
		case 's':
			if len(rest) >= 19 && strings.EqualFold(rest[:3], "sk-") {
				n := 3
				for ; n < 19; n++ {
					c := rest[n]
					if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
						break
					}
				}
				if n == 19 {
					return true
				}
			}
		case 'g':
			if len(rest) >= 4 && (rest[1]|0x20) == 'h' && rest[3] == '_' {
				switch rest[2] | 0x20 {
				case 'p', 'o', 'u', 's', 'r':
					return true
				}
			}
			if len(rest) >= 11 && strings.EqualFold(rest[:11], "github_pat_") {
				return true
			}
		case '-':
			if len(rest) >= 11 && strings.EqualFold(rest[:11], "-----BEGIN ") {
				return true
			}
		case 'b':
			if len(rest) >= 6 && strings.EqualFold(rest[:6], "bearer") {
				return true
			}
		}
	}
	return false
}

func credentialDelimiterOriginalMaterial(value any) bool {
	var inspect func(any, int) bool
	inspect = func(value any, depth int) bool {
		if depth > 64 {
			return true
		}
		switch value := value.(type) {
		case nil, bool, float64, float32, int, int64, int32, uint, uint64, uint32, json.Number:
			return false
		case string:
			// Every ASCII match starts with one of these letters or a dash.
			// Keep Unicode case folding and invalid UTF-8 on the regexp path.
			if strings.IndexFunc(value, func(r rune) bool {
				return r >= 128 || r == 's' || r == 'S' || r == 'g' || r == 'G' || r == '-' || r == 'b' || r == 'B'
			}) < 0 {
				return false
			}
			return credentialDelimiterOriginalPossible(value) && nativePlanCredential.MatchString(value)
		case []string:
			for _, item := range value {
				if inspect(item, depth+1) {
					return true
				}
			}
		case []any:
			for _, item := range value {
				if inspect(item, depth+1) {
					return true
				}
			}
		case map[string]any:
			for key, item := range value {
				if inspect(key, depth+1) || inspect(item, depth+1) {
					return true
				}
			}
		case NativePlanSelection:
			if inspect(value.NativeRole, depth+1) || inspect(value.Workspace, depth+1) || inspect(value.Inputs, depth) {
				return true
			}
			for _, skill := range value.Skills {
				if inspect(skill.Input, depth+1) || inspect(skill.Prefix, depth+1) {
					return true
				}
			}
		default:
			return true
		}
		return false
	}
	return inspect(value, 0)
}

func TestCredentialDelimiterOriginalAgreement(t *testing.T) {
	prefixes := []string{"sk-", "SK-ant-", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "-----BEGIN PRIVATE KEY-----", "-----BEGIN RSA PRIVATE KEY-----", "-----BEGIN EC PRIVATE KEY-----", "-----BEGIN OPENSSH PRIVATE KEY-----", "bearer ", "BEARER\t"}
	check := func(v string) {
		t.Helper()
		if nativePlanCredentialPossiblePrefix(v) != credentialDelimiterOriginalPossible(v) || nativePlanCredentialMaterial(v) != credentialDelimiterOriginalMaterial(v) {
			t.Fatalf("old predicate differs for %q", v)
		}
	}
	for _, prefix := range prefixes {
		v := prefix + strings.Repeat("a", 20)
		for n := 0; n <= len(v); n++ {
			check(v[:n])
		}
		// Exercise bytes inside the prefix and at the minimum sk/token boundary,
		// in addition to lane/tail placement around the complete credential.
		for _, boundary := range []int{0, len(prefix) / 2, len(prefix) - 1, len(prefix), len(prefix) + 15, len(prefix) + 16} {
			for octet := 0; octet < 256; octet++ {
				b := string([]byte{byte(octet)})
				check(v[:boundary] + b + v[boundary:])
				check(v[:boundary] + b + v[boundary+1:])
			}
		}
		for lane := 0; lane < 24; lane++ {
			for octet := 0; octet < 256; octet++ {
				check(strings.Repeat("x", lane) + string([]byte{byte(octet)}) + v)
				check(v + strings.Repeat("x", lane) + string([]byte{byte(octet)}))
			}
		}
	}
	for _, v := range []string{"", "sk-aaaaaaaaaaaaaaaa", "sssk-ant-aaaaaaaaaaaaaaaa", "gggithub_pat_aaaaaaaaaaaaaaaa", "------BEGIN PRIVATE KEY-----", "bbearer aaaaaaaaaaaaaaaa", "ſK-aaaaaaaaaaaaaaaa", "ghſ_aaaaaaaaaaaaaaaa", "-----BEGIN OPENſSH PRIVATE KEY-----", strings.Repeat("sSgG bB---___bear er sk-short ghx_", 4096)} {
		check(v)
	}
}
func TestCredentialDelimiterRecursiveRefusals(t *testing.T) {
	values := []any{nil, true, 1, json.Number("1"), []string{"ordinary", "sk-aaaaaaaaaaaaaaaa"}, []any{"ordinary", map[string]any{"Bearer aaaaaaaaaaaa": nil}}, NativePlanSelection{Inputs: map[string]any{"k": "ghp_aaaaaaaaaaaaaaaa"}}, struct{ Value string }{"ordinary"}, uint16(1)}
	deep := any("ordinary")
	for i := 0; i < 66; i++ {
		deep = []any{deep}
	}
	values = append(values, deep)
	for _, v := range values {
		if nativePlanCredentialMaterial(v) != credentialDelimiterOriginalMaterial(v) {
			t.Fatalf("recursive predicate differs for %T", v)
		}
	}
}
