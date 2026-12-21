package integration

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestInstallScript serves a fake release folder and runs scripts/install.sh against it.
func TestInstallScript(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		if _, err := exec.LookPath("wget"); err != nil {
			t.Skip("needs curl or wget")
		}
	}
	script, err := filepath.Abs("../../scripts/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.ReadFile(loghubBin)
	if err != nil {
		t.Fatal(err)
	}
	asset := "loghub-linux-" + runtime.GOARCH

	run := func(t *testing.T, sums string, env ...string) (string, string, error) {
		release := t.TempDir()
		writeFile(t, filepath.Join(release, asset), string(bin))
		writeFile(t, filepath.Join(release, "SHA256SUMS"), sums)
		srv := httptest.NewServer(http.FileServer(http.Dir(release)))
		t.Cleanup(srv.Close)
		dest := filepath.Join(t.TempDir(), "bin")
		cmd := exec.Command("sh", script)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "LOGHUB_BASE_URL=" + srv.URL + "/", "LOGHUB_INSTALL_DIR=" + dest}, env...)
		out, err := cmd.CombinedOutput()
		return string(out), filepath.Join(dest, "loghub"), err
	}
	goodSums := fmt.Sprintf("%x  %s\n%x  loghub-linux-other\n", sha256.Sum256(bin), asset, sha256.Sum256(nil))

	t.Run("installs verified binary", func(t *testing.T) {
		out, installed, err := run(t, goodSums)
		if err != nil {
			t.Fatalf("install.sh: %v\n%s", err, out)
		}
		v, err := exec.Command(installed, "version").Output()
		if err != nil || !strings.Contains(string(v), testVersion) || !strings.Contains(out, "Installed loghub "+testVersion) {
			t.Fatalf("installed binary: %v %q\nscript output:\n%s", err, v, out)
		}
	})

	t.Run("rejects checksum mismatch", func(t *testing.T) {
		out, installed, err := run(t, fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte("tampered")), asset))
		if err == nil || !strings.Contains(out, "checksum verification failed") {
			t.Fatalf("want checksum failure, got err=%v\n%s", err, out)
		}
		if _, err := os.Stat(installed); err == nil {
			t.Fatal("binary was installed despite checksum mismatch")
		}
	})

	t.Run("unpublished script needs a base URL", func(t *testing.T) {
		out, err := exec.Command("sh", script).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "set LOGHUB_BASE_URL") {
			t.Fatalf("want base URL error, got err=%v\n%s", err, out)
		}
	})
}
