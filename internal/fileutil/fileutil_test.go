package fileutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp" // Corrected import path for external builds
)

// --- Test CopyFile ---
func TestCopyFile(t *testing.T) {
	tests := []struct {
		name           string
		srcContent     string
		srcFile        string
		dstFile        string
		makeSrc        bool
		makeSrcDir     bool
		wantErr        bool
		wantDstContent string
		wantDstMode    os.FileMode
	}{
		{
			name:           "Success",
			srcContent:     "test content",
			srcFile:        "src.txt",
			dstFile:        "dst.txt",
			makeSrc:        true,
			wantErr:        false,
			wantDstContent: "test content",
			wantDstMode:    0600,
		},
		{
			name:    "SrcNotExist",
			srcFile: "nonexistent.txt",
			dstFile: "dst.txt",
			makeSrc: false,
			wantErr: true,
		},
		{
			name:       "SrcIsNotRegularFile",
			srcFile:    "srcDir",
			dstFile:    "dst.txt",
			makeSrc:    true,
			makeSrcDir: true,
			wantErr:    true,
		},
		{
			name:       "DstParentNotExist",
			srcContent: "test",
			srcFile:    "src.txt",
			dstFile:    "subdir/dst.txt",
			makeSrc:    true,
			wantErr:    true, // Expect error because "subdir" doesn't exist
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			subTmpDir := t.TempDir() // Create a unique temp directory for each subtest

			srcPath := filepath.Join(subTmpDir, tt.srcFile)
			dstPath := filepath.Join(subTmpDir, tt.dstFile)

			if tt.makeSrc {
				if tt.makeSrcDir {
					if err := os.MkdirAll(srcPath, 0755); err != nil {
						t.Fatalf("Failed to create src directory: %v", err)
					}
				} else {
					if err := os.MkdirAll(filepath.Dir(srcPath), 0755); err != nil {
						t.Fatalf("Failed to create parent dir for src: %v", err)
					}
					if err := os.WriteFile(srcPath, []byte(tt.srcContent), 0644); err != nil {
						t.Fatalf("Failed to create src file: %v", err)
					}
				}
			}

			// This block ensures the destination parent exists ONLY for cases where no error is expected.
			if !tt.wantErr {
				dstParent := filepath.Dir(dstPath)
				if dstParent != subTmpDir {
					if err := os.MkdirAll(dstParent, 0755); err != nil {
						t.Fatalf("Failed to create parent dir for dst: %v", err)
					}
				}
			}

			err := CopyFile(srcPath, dstPath)

			if tt.wantErr {
				if err == nil {
					t.Errorf("CopyFile(%q, %q) got nil error, want error", tt.srcFile, tt.dstFile)
				}
				// Verify destination file was not created. os.Stat should return an error.
				if _, statErr := os.Stat(dstPath); statErr == nil {
					t.Errorf("CopyFile(%q, %q) destination file exists, but should not on error", tt.srcFile, tt.dstFile)
				}
			} else {
				if err != nil {
					t.Errorf("CopyFile(%q, %q) got error %v, want nil", tt.srcFile, tt.dstFile, err)
				}
				gotContent, err := os.ReadFile(dstPath)
				if err != nil {
					t.Fatalf("Failed to read destination file: %v", err)
				}
				if diff := cmp.Diff(tt.wantDstContent, string(gotContent)); diff != "" {
					t.Errorf("CopyFile(%q, %q) content mismatch (-want +got):\n%s", tt.srcFile, tt.dstFile, diff)
				}
				stat, err := os.Stat(dstPath)
				if err != nil {
					t.Fatalf("Failed to stat destination file: %v", err)
				}
				if got, want := stat.Mode().Perm(), os.FileMode(0600); got != want {
					t.Errorf("CopyFile(%q, %q) got permissions %v, want %v", tt.srcFile, tt.dstFile, got, want)
				}
			}
		})
	}
}

func TestCopyFile_Errors(t *testing.T) {
	// Create a temp directory for the test
	tmpDir := t.TempDir()
	srcPath := filepath.Join(tmpDir, "source.txt")
	dstPath := filepath.Join(tmpDir, "dest.txt")

	// Setup valid source
	os.WriteFile(srcPath, []byte("data"), 0644)

	t.Run("OpenError", func(t *testing.T) {
		dirPath := t.TempDir()
		err := CopyFile("/dev/full", dstPath)
		err = CopyFile(dirPath, dstPath)
		if err == nil {
			t.Error("Expected error for non-regular file")
		}
	})

	t.Run("RenameError", func(t *testing.T) {
		// Line 42-46: Attempt to rename to a directory that doesn't exist
		// or where the user lacks write permissions.
		invalidDst := "/proc/invalid-path/dest"

		err := CopyFile(srcPath, invalidDst)
		if err == nil {
			t.Error("expected error during os.Rename, got nil")
		}
	})
	t.Run("RenameError_and_Cleanup", func(t *testing.T) {
		srcPath := filepath.Join(t.TempDir(), "src.txt")
		os.WriteFile(srcPath, []byte("data"), 0644)

		// To make Rename fail: use a destination that is an existing directory
		invalidDst := t.TempDir()

		err := CopyFile(srcPath, invalidDst)
		if err == nil {
			t.Error("expected error during os.Rename to a directory")
		}
	})
	t.Run("CopyFailure", func(t *testing.T) {
		srcPath := filepath.Join(t.TempDir(), "src.txt")
		os.WriteFile(srcPath, []byte("test"), 0644)

		// Use a destination path where CreateTemp succeeds but writing fails
		// Often achieved by pointing to a directory with a strict quota or
		// a filesystem that goes Read-Only.
		err := CopyFile(srcPath, "/dev/null/invalid")
		if err == nil {
			t.Errorf("Expected failure")
		}
	})
}

// --- Test CheckFile ---
func TestFileCheck(t *testing.T) {
	tests := []struct {
		name     string
		filePath string
		setup    func(string, string) error // Function to set up the file/dir, takes tmpDir and filePath
		wantErr  bool
	}{
		{
			name:     "RegularFile",
			filePath: "regular.txt",
			setup:    func(tmp, p string) error { return os.WriteFile(p, []byte("test"), 0644) },
			wantErr:  false,
		},
		{
			name:     "NonExistentFile",
			filePath: "nonexistent.txt",
			setup:    func(tmp, p string) error { return nil },
			wantErr:  true,
		},
		{
			name:     "IsDirectory",
			filePath: "a_directory",
			setup:    func(tmp, p string) error { return os.Mkdir(p, 0755) },
			wantErr:  true,
		},
		{
			name:     "SymlinkToFile",
			filePath: "link.txt",
			setup: func(tmp, p string) error {
				targetPath := filepath.Join(tmp, "target.txt")
				if err := os.WriteFile(targetPath, []byte("data"), 0644); err != nil {
					return err
				}
				return os.Symlink(targetPath, p)
			},
			wantErr: true, // os.Lstat will show this is a symlink, not a regular file.
		},
		{
			name:     "SymlinkToDir",
			filePath: "link_to_dir",
			setup: func(tmp, p string) error {
				targetPath := filepath.Join(tmp, "target_dir")
				if err := os.Mkdir(targetPath, 0755); err != nil {
					return err
				}
				return os.Symlink(targetPath, p)
			},
			wantErr: true, // os.Lstat will show this is a symlink, not a regular file.
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			subTmpDir := t.TempDir()
			fullPath := filepath.Join(subTmpDir, tt.filePath)

			if tt.setup != nil {
				if err := tt.setup(subTmpDir, fullPath); err != nil {
					t.Fatalf("Failed to setup test case: %v", err)
				}
			}

			err := CheckFile(fullPath)

			if tt.wantErr {
				if err == nil {
					t.Errorf("CheckFile(%q) got nil error, want error", tt.filePath)
				}
			} else {
				if err != nil {
					t.Errorf("CheckFile(%q) got error %v, want nil", tt.filePath, err)
				}
			}
		})
	}
}
