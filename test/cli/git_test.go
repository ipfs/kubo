package cli

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/ipfs/kubo/test/cli/harness"
	"github.com/stretchr/testify/require"
)

func TestDagGetGitTreeLinks(t *testing.T) {
	t.Parallel()
	node := harness.NewT(t).NewNode().Init()

	put := func(object []byte, hash string) string {
		return node.PipeToIPFS(bytes.NewReader(object), "block", "put",
			"--cid-codec=git-raw", "--mhtype="+hash).Stdout.Trimmed()
	}

	// Git stores binary object IDs in tree entries. The CID of the
	// enclosing block can use SHA-256 for either Git object format.
	blob := []byte("blob 6\x00hello\n")
	sha1ID := sha1.Sum(blob)
	sha256ID := sha256.Sum256(blob)
	for _, tc := range []struct {
		hash string
		id   []byte
	}{
		{"sha1", sha1ID[:]},
		{"sha2-256", sha256ID[:]},
	} {
		t.Run(tc.hash, func(t *testing.T) {
			blobCID := put(blob, tc.hash)
			entry := append([]byte("100644 hello\x00"), tc.id...)
			tree := fmt.Appendf(nil, "tree %d\x00", len(entry))
			treeCID := put(append(tree, entry...), "sha2-256")

			result := node.RunIPFS("dag", "get", treeCID)
			if tc.hash == "sha2-256" && result.ExitCode() != 0 {
				// A SHA-1-only decoder can reject the tree instead of
				// returning a link made from the first 20 bytes.
				require.Equal(t, 1, result.ExitCode())
				require.Regexp(t, "(?i)git|tree|object ID|unexpected EOF|trailing data", result.Stderr.String())
				return
			}
			require.Equal(t, 0, result.ExitCode(), result.Stderr.String())
			want := fmt.Sprintf(`{"hello":{"mode":"100644","hash":{"/":%q}}}`, blobCID)
			require.JSONEq(t, want, result.Stdout.String())
		})
	}
}
