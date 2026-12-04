//go:build windows

package fsmount

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestValidMountPoint(t *testing.T) {
	tests := []struct {
		mountPoint string
		valid      bool
	}{
		{"", true},
		{"C:", true},
		{"Z:", true},
		{"A:", true},
		{"1:", false},
		{"C", false},
		{"CC:", false},
		{"C::", false},
		{"C:/", false},
		{"C:\\", false},
		{"C:extra", false},
	}

	for _, test := range tests {
		err := validateMountPoint(test.mountPoint)
		if (err == nil) != test.valid {
			t.Errorf("validateMountPoint(%q) = %v; want valid=%v", test.mountPoint, err, test.valid)
		}
	}
}

func TestMountOptionsSetTheFileSecurity(t *testing.T) {
	opts := mountOpts(MountParams{FileSecurity: "D:P(A;;FA;;;WD)"})
	if !slices.Contains(opts, "FileSecurity=D:P(A;;FA;;;WD)") {
		t.Errorf("mountOpts = %v; want it to contain the FileSecurity option", opts)
	}
	if slices.ContainsFunc(mountOpts(MountParams{}), func(opt string) bool { return strings.HasPrefix(opt, "FileSecurity=") }) {
		t.Error("mountOpts without FileSecurity sets the FileSecurity option")
	}
}

func TestMountOptionsNameTheFileSystemAndUNCPath(t *testing.T) {
	tests := []struct {
		params MountParams
		want   []string
	}{
		{MountParams{VolumeName: "Acme"}, []string{`--VolumePrefix=\Files\Acme`, "FileSystemName=Files.com"}},
		{
			MountParams{VolumeName: "Photos", FileSystemName: "ExpanDrive", UNCServerName: "ExpanDrive"},
			[]string{`--VolumePrefix=\ExpanDrive\Photos`, "FileSystemName=ExpanDrive"},
		},
	}

	for _, test := range tests {
		opts := mountOpts(test.params)
		for _, want := range test.want {
			if !slices.Contains(opts, want) {
				t.Errorf("mountOpts(%+v) = %v; want it to contain %q", test.params, opts, want)
			}
		}
	}
}

func TestPlatformFileModeRestrictsAccessToOwner(t *testing.T) {
	tests := []struct {
		name string
		mode uint32
		want uint32
	}{
		{name: "writable file", mode: 0o100644, want: 0o100600},
		{name: "read-only file", mode: 0o100444, want: 0o100400},
		{name: "writable directory", mode: 0o040755, want: 0o040700},
		{name: "read-only directory", mode: 0o040555, want: 0o040500},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := platformFileMode(test.mode); got != test.want {
				t.Fatalf("platformFileMode(%o) = %o, want %o", test.mode, got, test.want)
			}
		})
	}
}

func TestOpenLocalFileAllowsRenameWhileOpen(t *testing.T) {
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "illustrator.tmp")
	newPath := filepath.Join(dir, "~ai-rename.tmp")

	f, err := openLocalFile(oldPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("openLocalFile failed: %v", err)
	}
	defer f.Close()

	if _, err := f.Write([]byte("test")); err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	if err := os.Rename(oldPath, newPath); err != nil {
		t.Fatalf("Rename while file is open failed: %v", err)
	}
}
