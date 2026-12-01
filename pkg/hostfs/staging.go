package hostfs

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// StagingDir pins a validated destination's parent for staging and publication.
type StagingDir struct {
	*os.File
}

const stagingDirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// OpenStagingDir opens the parent of an allowlisted logical path without
// following directory symlinks. A zero createMode requires existing directories.
func OpenStagingDir(mapper Mapper, logicalPath string, createMode os.FileMode) (*StagingDir, error) {
	root := mapper.Mount
	if _, err := os.Lstat(root); os.IsNotExist(err) {
		root = "/"
	} else if err != nil {
		return nil, err
	}
	path := filepath.Clean(logicalPath)
	if !filepath.IsAbs(path) {
		return nil, os.ErrInvalid
	}
	if len(path) >= 4096 {
		return nil, unix.ENAMETOOLONG
	}
	if mapper.PreserveMapped && root != "/" && strings.HasPrefix(path, root+"/") {
		path = strings.TrimPrefix(path, root)
	}

	fd, err := unix.Open(root, stagingDirFlags, 0)
	if err != nil {
		return nil, stagingDirError(root, err)
	}
	for dir := range strings.SplitSeq(strings.TrimPrefix(filepath.Dir(path), "/"), "/") {
		if dir == "" {
			continue
		}
		next, err := unix.Openat(fd, dir, stagingDirFlags, 0)
		if err == unix.ENOENT && createMode != 0 {
			err = unix.Mkdirat(fd, dir, uint32(createMode.Perm()))
			if err == nil || err == unix.EEXIST {
				next, err = unix.Openat(fd, dir, stagingDirFlags, 0)
			}
		}
		unix.Close(fd)
		if err != nil {
			return nil, stagingDirError(dir, err)
		}
		fd = next
	}
	return &StagingDir{File: os.NewFile(uintptr(fd), filepath.Dir(logicalPath))}, nil
}

func stagingDirError(dir string, err error) error {
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		err = os.ErrPermission
	}
	return &os.PathError{Op: "open staging directory", Path: dir, Err: err}
}

// CreateTemp opens an exclusive, private file within the pinned directory.
func (dir *StagingDir) CreateTemp() (*os.File, error) {
	for {
		name := ".upload-" + rand.Text() + ".tmp"
		f, err := dir.Create(name, 0600)
		if err == unix.EEXIST {
			continue
		}
		return f, err
	}
}

// CreateTempDir makes a private staging directory within the pinned parent.
func (dir *StagingDir) CreateTempDir() (*StagingDir, error) {
	for {
		name := ".upload-" + rand.Text()
		fd := int(dir.Fd())
		if err := unix.Mkdirat(fd, name, 0700); err != nil {
			if err == unix.EEXIST {
				continue
			}
			return nil, err
		}
		child, err := unix.Openat(fd, name, stagingDirFlags, 0)
		if err != nil {
			unix.Unlinkat(fd, name, unix.AT_REMOVEDIR)
			return nil, err
		}
		return &StagingDir{File: os.NewFile(uintptr(child), name)}, nil
	}
}

// Create opens a new staging file with the given mode and inherited umask.
func (dir *StagingDir) Create(name string, mode os.FileMode) (*os.File, error) {
	if !isStagingName(name) {
		return nil, os.ErrInvalid
	}
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, uint32(mode.Perm()))
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

// Publish renames the staged file within the pinned directory.
func (dir *StagingDir) Publish(tempName, name string) error {
	return dir.PublishFrom(dir, tempName, name)
}

// PublishFrom renames a staged file between pinned directories.
func (dir *StagingDir) PublishFrom(src *StagingDir, tempName, name string) error {
	if !isStagingName(tempName) || !isStagingName(name) {
		return os.ErrInvalid
	}
	return unix.Renameat(int(src.Fd()), tempName, int(dir.Fd()), name)
}

// Remove unlinks an entry or removes an empty directory within the pinned directory.
func (dir *StagingDir) Remove(name string) error {
	if !isStagingName(name) {
		return os.ErrInvalid
	}
	fd := int(dir.Fd())
	err := unix.Unlinkat(fd, name, 0)
	if err == unix.EISDIR || err == unix.EPERM {
		if directoryErr := unix.Unlinkat(fd, name, unix.AT_REMOVEDIR); directoryErr != unix.ENOTDIR {
			return directoryErr
		}
	}
	return err
}

func isStagingName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsRune(name, '/')
}
