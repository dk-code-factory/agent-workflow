//go:build linux

package process

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const sourceMountInfoLimit = 64 << 10

// CheckCapturedSourceMount requires the engine's one fixed kernel read-only
// mount. Image permissions alone never satisfy this prerequisite.
func CheckCapturedSourceMount() error {
	fd, err := unix.Open(CapturedSourceMount, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var before unix.Stat_t
	if err = unix.Fstat(fd, &before); err != nil || before.Mode&unix.S_IFMT != unix.S_IFDIR || before.Mode&07777 != 0555 {
		return fmt.Errorf("captured source requires immutable real directory0555")
	}
	first, err := readSourceMountInfo()
	if err != nil {
		return err
	}
	if err = sourceMountInfo(first, &before); err != nil {
		return err
	}
	var filesystem unix.Statfs_t
	if err = unix.Fstatfs(fd, &filesystem); err != nil || filesystem.Flags&unix.ST_RDONLY == 0 {
		return fmt.Errorf("captured source filesystem is not kernel read-only")
	}
	var opened, named unix.Stat_t
	if unix.Fstat(fd, &opened) != nil || unix.Lstat(CapturedSourceMount, &named) != nil ||
		opened.Dev != before.Dev || opened.Ino != before.Ino || opened.Mode != before.Mode ||
		named.Dev != opened.Dev || named.Ino != opened.Ino || named.Mode != opened.Mode {
		return fmt.Errorf("captured source mount association changed")
	}
	last, err := readSourceMountInfo()
	if err != nil || !bytes.Equal(first, last) {
		return fmt.Errorf("captured source mount table changed")
	}
	return nil
}

func readSourceMountInfo() ([]byte, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, sourceMountInfoLimit+1))
	if err != nil || len(raw) == 0 || len(raw) > sourceMountInfoLimit {
		return nil, fmt.Errorf("captured source mount table unavailable or oversized")
	}
	return raw, nil
}

func mountInfoPath(value string) (string, error) {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] != '\\' {
			out.WriteByte(value[i])
			continue
		}
		if i+3 >= len(value) {
			return "", fmt.Errorf("invalid mount path escape")
		}
		var decoded byte
		switch value[i+1 : i+4] {
		case "040":
			decoded = ' '
		case "011":
			decoded = '\t'
		case "012":
			decoded = '\n'
		case "134":
			decoded = '\\'
		default:
			return "", fmt.Errorf("unsupported mount path escape")
		}
		out.WriteByte(decoded)
		i += 3
	}
	return out.String(), nil
}

func sourceMountInfo(raw []byte, directory *unix.Stat_t) error {
	if len(raw) == 0 || len(raw) > sourceMountInfoLimit || raw[len(raw)-1] != '\n' {
		return fmt.Errorf("incomplete captured source mount table")
	}
	found := 0
	ids := map[uint64]bool{}
	for _, line := range strings.Split(string(raw[:len(raw)-1]), "\n") {
		parts := strings.Split(line, " - ")
		if len(parts) != 2 {
			return fmt.Errorf("malformed mount table separator")
		}
		fields, tail := strings.Fields(parts[0]), strings.Fields(parts[1])
		if len(fields) < 6 || len(tail) != 3 {
			return fmt.Errorf("malformed mount table fields")
		}
		id, e1 := strconv.ParseUint(fields[0], 10, 64)
		_, e2 := strconv.ParseUint(fields[1], 10, 64)
		device := strings.Split(fields[2], ":")
		if e1 != nil || e2 != nil || id == 0 || ids[id] || len(device) != 2 {
			return fmt.Errorf("invalid mount table identity")
		}
		ids[id] = true
		for _, optional := range fields[6:] {
			if optional == "unbindable" {
				continue
			}
			key, value, ok := strings.Cut(optional, ":")
			number, err := strconv.ParseUint(value, 10, 64)
			if !ok || err != nil || number == 0 || (key != "shared" && key != "master" && key != "propagate_from") {
				return fmt.Errorf("unsupported mount table optional field")
			}
		}
		major, e1 := strconv.ParseUint(device[0], 10, 32)
		minor, e2 := strconv.ParseUint(device[1], 10, 32)
		root, e3 := mountInfoPath(fields[3])
		target, e4 := mountInfoPath(fields[4])
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil || !strings.HasPrefix(root, "/") || !strings.HasPrefix(target, "/") {
			return fmt.Errorf("invalid mount table path/device")
		}
		if strings.HasPrefix(target, CapturedSourceMount+"/") {
			return fmt.Errorf("captured source contains a descendant mount")
		}
		if target != CapturedSourceMount {
			continue
		}
		found++
		options := strings.Split(fields[5], ",")
		ro, rw := 0, 0
		for _, option := range options {
			if option == "ro" {
				ro++
			}
			if option == "rw" {
				rw++
			}
		}
		if ro != 1 || rw != 0 || major != uint64(unix.Major(directory.Dev)) || minor != uint64(unix.Minor(directory.Dev)) {
			return fmt.Errorf("captured source mount is not the held read-only device")
		}
	}
	if found != 1 {
		return fmt.Errorf("captured source requires exactly one distinct fixed mount")
	}
	return nil
}
