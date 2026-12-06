package workflows

import (
	"path/filepath"
	"testing"
)

func TestNativePlanOwnedAssetReadIndependentPayloadHashAndFreshNextCall(t *testing.T) {
	s, b, d := ownedAssetReadFixture(t)
	names := []string{filepath.Join(d, "files/data/raw.bin"), filepath.Join(d, "files/nested/script.sh"), filepath.Join(d, "files/files")}
	w := watchBundleReads(t, names...)
	if _, err := oldOwnedAssetRead(s, b); err != nil {
		t.Fatal(err)
	}
	oldCounts := w.opens(t)
	for _, name := range names {
		count := oldCounts[name]
		if count != 2 {
			t.Fatalf("frozen original source open count %s=%d; want2", name, count)
		}
	}
	if _, err := s.readNativePlanBundleLegacyContext(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	fallbackCounts := w.opens(t)
	for _, name := range names {
		if fallbackCounts[name] != 2 {
			t.Fatalf("compatibility path lost independent source read %s=%d; want2", name, fallbackCounts[name])
		}
	}
	for call := 0; call < 2; call++ {
		if _, err := s.readNativePlanBundleContext(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		counts := w.opens(t)
		for _, name := range names {
			if counts[name] != 2 {
				t.Fatalf("fresh owned source call%d open count %s=%d; want2 independent content reads", call, name, counts[name])
			}
		}
	}
}
