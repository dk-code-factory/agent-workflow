package process

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ErrManagedContainerAlias observes the trusted image guardian's pre-exec
// rejection. It grants no authority and does not authenticate an image owner.
var ErrManagedContainerAlias = errors.New("managed container executable symlink rejected before execution")

const managedImageRejectionPrefix = "agent-workflow-managed-image-rejection-v1="
const managedContainerLifetimeFailure = "container lifetime or cleanup could not be confirmed"

type managedContainerAliasError struct {
	digest string
	size   int64
	cause  error
}

func (e *managedContainerAliasError) Error() string { return ErrManagedContainerAlias.Error() }
func (e *managedContainerAliasError) Unwrap() error {
	return errors.Join(ErrManagedContainerAlias, e.cause)
}

type managedImageRejection struct {
	Reason      string `json:"reason"`
	OwnerSHA256 string `json:"owner_sha256"`
	ImageSHA256 string `json:"image_sha256"`
	ImageBytes  int64  `json:"image_bytes"`
}

func managedImageHex(value string, size int) bool {
	return len(value) == size && strings.Trim(value, "0123456789abcdef") == ""
}

// Emit only the fixed rejection category and public executable tuple. The
// ownership token and underlying error, paths and environment never cross here.
func writeManagedImageRejection(out io.Writer, failure error, token string) {
	var alias *managedContainerAliasError
	if !errors.As(failure, &alias) || !managedImageHex(token, 32) || !managedImageHex(alias.digest, 64) || alias.size <= 0 || alias.size > 1<<30 {
		return
	}
	owner := sha256.Sum256([]byte(token))
	frame := managedImageRejection{"symlink", hex.EncodeToString(owner[:]), alias.digest, alias.size}
	raw, _ := json.Marshal(frame)
	_, _ = fmt.Fprintf(out, "%s%s\n", managedImageRejectionPrefix, raw)
}

// ManagedContainerImageRejection decodes one complete bounded guardian frame.
// The caller must also establish owned Wait, exit 125 and uncancelled invocation.
// Missing, ambiguous or foreign evidence never becomes identity rejection.
func ManagedContainerImageRejection(stderr []byte, token, digest string, size int64) error {
	if len(stderr) > 4096 || !bytes.HasSuffix(stderr, []byte("\n")) || !managedImageHex(token, 32) || !managedImageHex(digest, 64) || size <= 0 || size > 1<<30 {
		return nil
	}
	lines := bytes.Split(stderr, []byte("\n"))
	if len(lines) != 3 || string(lines[0]) != managedContainerLifetimeFailure || !bytes.HasPrefix(lines[1], []byte(managedImageRejectionPrefix)) || len(lines[2]) != 0 {
		return nil
	}
	found := lines[1][len(managedImageRejectionPrefix):]
	var frame managedImageRejection
	if found == nil || json.Unmarshal(found, &frame) != nil {
		return nil
	}
	canonical, _ := json.Marshal(frame)
	owner := sha256.Sum256([]byte(token))
	if !bytes.Equal(canonical, found) || frame.Reason != "symlink" || frame.OwnerSHA256 != hex.EncodeToString(owner[:]) || frame.ImageSHA256 != digest || frame.ImageBytes != size {
		return nil
	}
	return ErrManagedContainerAlias
}
