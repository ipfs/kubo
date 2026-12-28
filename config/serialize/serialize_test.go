package fsrepo

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	config "github.com/ipfs/kubo/config"
	"github.com/stretchr/testify/require"
)

func TestConfig(t *testing.T) {
	const filename = ".ipfsconfig"
	cfgWritten := new(config.Config)
	cfgWritten.Identity.PeerID = "faketest"

	err := WriteConfigFile(filename, cfgWritten)
	if err != nil {
		t.Fatal(err)
	}
	cfgRead, err := Load(filename)
	if err != nil {
		t.Fatal(err)
	}
	if cfgWritten.Identity.PeerID != cfgRead.Identity.PeerID {
		t.Fatal()
	}
	st, err := os.Stat(filename)
	if err != nil {
		t.Fatalf("cannot stat config file: %v", err)
	}

	if runtime.GOOS != "windows" { // see https://golang.org/src/os/types_windows.go
		if g := st.Mode().Perm(); g&0o117 != 0 {
			t.Fatalf("config file should not be executable or accessible to world: %v", g)
		}
	}
}

func TestWriteConfigFileKeepsOldFileOnError(t *testing.T) {
	dir := t.TempDir()
	filename := filepath.Join(dir, "config")
	require.NoError(t, WriteConfigFile(filename, map[string]any{"a": "old"}))
	before, err := os.ReadFile(filename)
	require.NoError(t, err)

	// a channel has no JSON form, so writing the new config fails
	require.Error(t, WriteConfigFile(filename, map[string]any{"a": make(chan int)}))

	after, err := os.ReadFile(filename)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after))
	requireOnlyEntry(t, dir, "config")
}

func TestWriteConfigFileReportsFailedRename(t *testing.T) {
	dir := t.TempDir()
	filename := filepath.Join(dir, "config")
	// a file cannot be renamed over a non-empty directory
	require.NoError(t, os.MkdirAll(filepath.Join(filename, "sub"), 0o755))

	require.Error(t, WriteConfigFile(filename, map[string]any{"a": "new"}))
	requireOnlyEntry(t, dir, "config")
}

// requireOnlyEntry checks that no temporary file, which could hold the private
// key, is left behind.
func requireOnlyEntry(t *testing.T, dir, name string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, name, entries[0].Name())
}
