package cmd

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeRelease puts a curl on PATH that serves one release from disk.
func fakeRelease(t *testing.T, tag string, goodChecksum bool) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "teldrive"), []byte("#!/bin/sh\necho "+tag+"\n"), 0o755))
	asset := fmt.Sprintf("bdrive-%s-%s-%s.tar.gz", tag, runtime.GOOS, runtime.GOARCH)
	require.NoError(t, exec.Command("tar", "-czf", filepath.Join(dir, asset), "-C", dir, "teldrive").Run())
	data, err := os.ReadFile(filepath.Join(dir, asset))
	require.NoError(t, err)
	sum := fmt.Sprintf("%x", sha256.Sum256(data))
	if !goodChecksum {
		sum = strings.Repeat("0", 64)
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bdrive_checksums.txt"), []byte(sum+"  "+asset+"\n"), 0o644))
	curl := `#!/bin/sh
out=""; url=""
while [ $# -gt 0 ]; do case "$1" in -o) out="$2"; shift ;; -w) shift ;; http*) url="$1" ;; esac; shift; done
case "$url" in
*/releases/latest) printf '%s' "https://github.com/x/releases/tag/` + tag + `" ;;
*) cp "` + dir + `/${url##*/}" "$out" ;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "curl"), []byte(curl), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func upgrade(t *testing.T, bin, current string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := runUpgradeScript(cmd, bin, current)
	return out.String(), err
}

func contents(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func installed(t *testing.T) (dir, bin string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("exercises the shell script")
	}
	dir = t.TempDir()
	bin = filepath.Join(dir, "teldrive")
	require.NoError(t, os.WriteFile(bin, []byte("one"), 0o755))
	return dir, bin
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestUpgradeKeepsExactlyOnePreviousBinary(t *testing.T) {
	dir, bin := installed(t)
	require.NoError(t, os.Mkdir(filepath.Join(dir, ".bdrive-upgrade.interrupted"), 0o755))

	fakeRelease(t, "2.0.0", true)
	out, err := upgrade(t, bin, "1.0.0")
	require.NoError(t, err, out)
	assert.Equal(t, "one", contents(t, bin+previousSuffix))
	second := contents(t, bin)

	fakeRelease(t, "3.0.0", true)
	out, err = upgrade(t, bin, "2.0.0")
	require.NoError(t, err, out)
	assert.Equal(t, second, contents(t, bin+previousSuffix))
	assert.Equal(t, []string{"teldrive", "teldrive.previous"}, files(t, dir))

	require.NoError(t, rollbackBinary(bin))
	assert.Equal(t, second, contents(t, bin))
	assert.Equal(t, []string{"teldrive", "teldrive.previous"}, files(t, dir))
}

func TestUpgradeRejectsBadChecksum(t *testing.T) {
	dir, bin := installed(t)
	fakeRelease(t, "2.0.0", false)
	out, err := upgrade(t, bin, "1.0.0")
	require.Error(t, err)
	assert.Contains(t, out, "checksum mismatch")
	assert.Equal(t, "one", contents(t, bin))
	assert.Equal(t, []string{"teldrive"}, files(t, dir))
}

func TestUpgradeSkipsWhenCurrentOrAhead(t *testing.T) {
	dir, bin := installed(t)
	fakeRelease(t, "2.0.0", true)
	for _, current := range []string{"2.0.0", "2.0.0-4-gabc1234"} {
		out, err := upgrade(t, bin, current)
		require.NoError(t, err, out)
		assert.Contains(t, out, "Nothing to do")
	}
	assert.Equal(t, []string{"teldrive"}, files(t, dir))
}

func TestRollbackNeedsAPreviousBinary(t *testing.T) {
	_, bin := installed(t)
	assert.ErrorContains(t, rollbackBinary(bin), "no previous binary")
	assert.Equal(t, "one", contents(t, bin))
}

func TestScriptEnvDropsPowerShellModulePathOnWindows(t *testing.T) {
	env := []string{"PATH=a", "PSModulePath=b", "psmodulepath=c"}
	assert.Equal(t, []string{"PATH=a"}, scriptEnv(append([]string(nil), env...), "windows"))
	assert.Equal(t, env, scriptEnv(env, "linux"))
}
