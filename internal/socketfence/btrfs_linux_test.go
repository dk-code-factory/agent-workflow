//go:build linux

package socketfence

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cilium/ebpf/btf"
)

func TestBtrfsSubvolumeDeviceMatchesEnrollment(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "policy")
	if out, err := exec.Command("cc", "-O2", "-Wall", "-Werror", "-o", binary, "bpf/fixture.c").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, tc := range []struct{ name, superDevice, subvolumeDevice, want string }{
		{"enrolled-subvolume", "999", "7", "0 0"},
		{"same-inode-other-subvolume", "7", "8", "-1 -1"},
		{"unavailable-root-device", "7", "0", "-1 -1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec.Command(binary, "42", "9", "123", tc.superDevice, "1", "0", "0", tc.subvolumeDevice).CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != tc.want {
				t.Fatalf("%s %v, want %s", out, err, tc.want)
			}
		})
	}
}

func btrfsTargetSpec(t *testing.T, types ...btf.Type) *btf.Spec {
	t.Helper()
	builder, err := btf.NewBuilder(types, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := builder.Marshal(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := btf.LoadSpecFromReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return spec
}

// Relocate the actual embedded instructions without loading any kernel program.
// The embedded inode lives at a deliberately different offset in this target.
func TestBtrfsRelocationsUseKernelOrModuleTypes(t *testing.T) {
	collection, err := loadFence()
	if err != nil {
		t.Fatal(err)
	}
	var peer, socket *btf.Struct
	if err := collection.Types.TypeByName("unix_sock", &peer); err != nil {
		t.Fatal(err)
	}
	if err := collection.Types.TypeByName("socket", &socket); err != nil {
		t.Fatal(err)
	}
	base := btrfsTargetSpec(t, peer, socket)
	var inode *btf.Struct
	if err := collection.Types.TypeByName("inode", &inode); err != nil {
		t.Fatal(err)
	}
	device := &btf.Int{Name: "dev_t", Size: 4}
	root := &btf.Struct{Name: "btrfs_root", Size: 24, Members: []btf.Member{{Name: "anon_dev", Type: device, Offset: 128}}}
	native := &btf.Struct{Name: "btrfs_inode", Size: 64, Members: []btf.Member{{Name: "root", Type: &btf.Pointer{Target: root}}, {Name: "vfs_inode", Type: inode, Offset: 256}}}
	module := btrfsTargetSpec(t, native, root)
	builtin := btrfsTargetSpec(t, peer, socket, native, root)
	for _, tc := range []struct {
		name    string
		targets []*btf.Spec
	}{
		{"builtin", []*btf.Spec{builtin}}, {"module", []*btf.Spec{base, module}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := requireBtrfsLayout(true, tc.targets); err != nil {
				t.Fatal(err)
			}
			for _, program := range collection.Programs {
				instructions := slices.Clone(program.Instructions)
				var relos []*btf.CORERelocation
				var indexes []int
				for i := range instructions {
					if relo := btf.CORERelocationMetadata(&instructions[i]); relo != nil {
						relos = append(relos, relo)
						indexes = append(indexes, i)
					}
				}
				fixups, err := btf.CORERelocate(relos, tc.targets, collection.ByteOrder, collection.Types.TypeID)
				if err != nil {
					t.Fatal(err)
				}
				changed := false
				for i, fixup := range fixups {
					before := instructions[indexes[i]]
					if err := fixup.Apply(&instructions[indexes[i]]); err != nil {
						t.Fatal(err)
					}
					if instructions[indexes[i]].Constant == btf.COREBadRelocationSentinel {
						t.Fatal("required Btrfs relocation was poisoned", relos[i])
					}
					if strings.Contains(relos[i].String(), "btrfs_inode") && (instructions[indexes[i]].Constant != before.Constant || instructions[indexes[i]].Offset != before.Offset) {
						changed = true
					}
				}
				if !changed {
					t.Fatal("embedded inode offset was not relocated")
				}
			}
		})
	}
	if err := requireBtrfsLayout(true, []*btf.Spec{base}); err == nil {
		t.Fatal("enrolled Btrfs socket accepted without identity layout")
	}
	if err := requireBtrfsLayout(false, []*btf.Spec{base}); err != nil {
		t.Fatal("unrelated filesystems require Btrfs metadata", err)
	}
}
