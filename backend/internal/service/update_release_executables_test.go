package service

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReleaseArchivesInstallAndRollbackBothExecutables(t *testing.T) {
	for _, format := range []string{"tar.gz", "zip"} {
		t.Run(format, func(t *testing.T) {
			installed, stage := t.TempDir(), t.TempDir()
			files := map[string]string{"sub2api": "new-server", nativeReleaseName(): "new-transport", "deploy/config.yaml": "unused"}
			archive := filepath.Join(stage, "release."+format)
			f, err := os.Create(archive)
			require.NoError(t, err)
			if format == "tar.gz" {
				gz := gzip.NewWriter(f)
				tr := tar.NewWriter(gz)
				for name, content := range files {
					require.NoError(t, tr.WriteHeader(&tar.Header{Name: name, Mode: 0755, Size: int64(len(content))}))
					_, err = tr.Write([]byte(content))
					require.NoError(t, err)
				}
				require.NoError(t, tr.Close())
				require.NoError(t, gz.Close())
			} else {
				zw := zip.NewWriter(f)
				for name, content := range files {
					w, err := zw.Create(name)
					require.NoError(t, err)
					_, err = w.Write([]byte(content))
					require.NoError(t, err)
				}
				require.NoError(t, zw.Close())
			}
			require.NoError(t, f.Close())
			require.NoError(t, extractReleaseExecutables(archive, stage))
			require.NoFileExists(t, filepath.Join(stage, "deploy", "config.yaml"))
			server, transport := filepath.Join(installed, "server"), filepath.Join(installed, nativeReleaseName())
			require.NoError(t, os.WriteFile(server, []byte("previous-server"), 0755))
			require.NoError(t, os.WriteFile(transport, []byte("previous-transport"), 0755))
			assertContents := func(path, value string) {
				t.Helper()
				b, e := os.ReadFile(path)
				require.NoError(t, e)
				require.Equal(t, value, string(b))
			}
			require.NoError(t, installReleaseExecutables(server, stage, false))
			assertContents(server, "new-server")
			assertContents(transport, "new-transport")
			require.NoError(t, installReleaseExecutables(server, t.TempDir(), true))
			assertContents(server, "previous-server")
			assertContents(transport, "previous-transport")
			// Force failure at the last rename, after the helper has changed.
			failed := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(failed, nativeReleaseName()), []byte("uncommitted"), 0755))
			require.Error(t, installReleaseExecutables(server, failed, false))
			assertContents(server, "previous-server")
			assertContents(transport, "previous-transport")
			// Older archives have only the Go executable.
			legacy := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(legacy, "sub2api"), []byte("legacy"), 0755))
			require.NoError(t, installReleaseExecutables(server, legacy, false))
			require.NoFileExists(t, transport)
			require.NoError(t, installReleaseExecutables(server, t.TempDir(), true))
			assertContents(server, "previous-server")
			assertContents(transport, "previous-transport")
		})
	}
}
