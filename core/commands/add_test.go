package commands

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ipfs/boxo/files"
	cmds "github.com/ipfs/go-ipfs-cmds"
	"github.com/stretchr/testify/require"
)

func rootDirectory(entries ...files.DirEntry) files.Directory {
	return files.NewSliceDirectory(entries)
}

func readMultipartAfterPreRun(t *testing.T, root files.Directory) string {
	t.Helper()
	req := &cmds.Request{
		Options: cmds.OptMap{},
		Files:   root,
	}
	require.NoError(t, AddCmd.PreRun(req, nil))
	body, err := io.ReadAll(files.NewMultiFileReader(req.Files, true, false))
	require.NoError(t, err)
	return string(body)
}

func TestValidateAddFiles(t *testing.T) {
	t.Run("regular single file remains readable after PreRun", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "hello.txt")
		require.NoError(t, os.WriteFile(path, []byte("hello world"), 0o600))

		node, err := files.NewSerialFile(path, true, mustLstat(t, path))
		require.NoError(t, err)
		body := readMultipartAfterPreRun(t, rootDirectory(
			files.FileEntry("hello.txt", node),
		))
		require.Contains(t, body, "hello world")
	})

	t.Run("directory contents remain readable after PreRun", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello world"), 0o600))

		node, err := files.NewSerialFile(dir, true, mustLstat(t, dir))
		require.NoError(t, err)
		body := readMultipartAfterPreRun(t, rootDirectory(
			files.FileEntry(filepath.Base(dir), node),
		))
		require.Contains(t, body, "hello world")
	})

	t.Run("reports unsupported socket before upload", func(t *testing.T) {
		dir, err := os.MkdirTemp("", "kubo-add-sock-")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		sockPath := filepath.Join(dir, "daemon.ipc")
		listener, err := net.Listen("unix", sockPath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = listener.Close() })

		node, err := files.NewSerialFile(dir, true, mustLstat(t, dir))
		require.NoError(t, err)
		req := &cmds.Request{
			Options: cmds.OptMap{},
			Files: rootDirectory(
				files.FileEntry(filepath.Base(dir), node),
			),
		}
		err = AddCmd.PreRun(req, nil)
		require.Error(t, err)
		require.ErrorContains(t, err, "unrecognized file type")
		require.ErrorContains(t, err, sockPath)
	})

	t.Run("does not close stdin", func(t *testing.T) {
		r := &trackingReadCloser{Reader: strings.NewReader("hello")}
		req := &cmds.Request{
			Options: cmds.OptMap{},
			Files: rootDirectory(
				files.FileEntry("stdin", files.NewReaderFile(r)),
			),
		}
		require.NoError(t, AddCmd.PreRun(req, nil))
		require.False(t, r.closed)
	})
}

func mustLstat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	return info
}

type trackingReadCloser struct {
	*strings.Reader
	closed bool
}

func (r *trackingReadCloser) Close() error {
	r.closed = true
	return nil
}
