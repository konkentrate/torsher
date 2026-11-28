//go:build rasterbar && linux

package rasterbar

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func statMtime(stat unix.Stat_t) float64 {
	return float64(stat.Mtim.Sec)*1000 + float64(stat.Mtim.Nsec)/1e6
}

func maintenanceIdentity(stat unix.Stat_t, item maintenancePath) bool {
	return stat.Mode&unix.S_IFMT == unix.S_IFREG && uint64(stat.Dev) == item.Device &&
		stat.Ino == item.Inode && stat.Size == item.Size && statMtime(stat) == item.Mtime
}

func openMaintenanceDir(root string) (int, error) {
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, errors.New("root_unavailable")
	}
	return fd, nil
}

// maintenanceParent opens the file's parent directory without following
// symlinks and verifies the recorded root identity.
func maintenanceParent(item maintenancePath) (root, parent int, name string, err error) {
	root, err = openMaintenanceDir(item.Root)
	if err != nil {
		return -1, -1, "", err
	}
	var info unix.Stat_t
	if unix.Fstat(root, &info) != nil || uint64(info.Dev) != item.RootDevice || info.Ino != item.RootInode {
		unix.Close(root)
		return -1, -1, "", errors.New("root_identity_changed")
	}
	rel, err := filepath.Rel(item.Root, item.Path)
	if err != nil || !isInside(item.Root, item.Path) {
		unix.Close(root)
		return -1, -1, "", errors.New("invalid_path")
	}
	parent, err = unix.Dup(root)
	if err != nil {
		unix.Close(root)
		return -1, -1, "", errors.New("root_unavailable")
	}
	for _, part := range strings.Split(filepath.Dir(rel), string(filepath.Separator)) {
		if part == "." {
			continue
		}
		next, openErr := unix.Openat(parent, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(parent)
		if openErr != nil {
			unix.Close(root)
			return -1, -1, "", errors.New("parent_unavailable")
		}
		parent = next
	}
	return root, parent, filepath.Base(rel), nil
}

func verifyManifestIdentities(manifest detachManifest) error {
	roots := map[string]unix.Stat_t{}
	for _, item := range manifest.Paths {
		if item.BaselineAbsent {
			var present unix.Stat_t
			if err := unix.Lstat(item.Path, &present); err == nil {
				return fmt.Errorf("%s reappeared", item.Path)
			}
			continue
		}
		root, parent, name, err := maintenanceParent(item)
		if err != nil {
			return err
		}
		if cached, ok := roots[item.Root]; ok {
			_ = cached
		} else {
			var rootStat unix.Stat_t
			if unix.Fstat(root, &rootStat) == nil {
				roots[item.Root] = rootStat
			}
		}
		var info unix.Stat_t
		err = unix.Fstatat(parent, name, &info, unix.AT_SYMLINK_NOFOLLOW)
		unix.Close(parent)
		unix.Close(root)
		if err != nil {
			return fmt.Errorf("%s is unavailable", item.Path)
		}
		if !maintenanceIdentity(info, item) {
			return fmt.Errorf("%s changed since the manifest was recorded", item.Path)
		}
	}
	return nil
}

func confirmMaintenanceUnchanged(item maintenancePath, stage string) error {
	if item.BaselineAbsent {
		var present unix.Stat_t
		if err := unix.Lstat(item.Path, &present); err == nil {
			return errors.New("baseline path reappeared")
		}
		return nil
	}
	root, parent, name, err := maintenanceParent(item)
	if err != nil {
		return err
	}
	defer unix.Close(root)
	defer unix.Close(parent)
	var info unix.Stat_t
	err = unix.Fstatat(parent, name, &info, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil {
		if !maintenanceIdentity(info, item) {
			return errors.New("file_identity_changed")
		}
		return nil
	}
	if !errors.Is(err, unix.ENOENT) {
		return errors.New("file_unavailable")
	}
	if stage != "" {
		if err := unix.Fstatat(parent, stage, &info, unix.AT_SYMLINK_NOFOLLOW); err == nil && maintenanceIdentity(info, item) {
			return nil
		}
	}
	return errors.New("file_changed")
}

func safeMaintenanceUnlink(item maintenancePath, stage string) error {
	root, parent, name, err := maintenanceParent(item)
	if err != nil {
		return err
	}
	defer unix.Close(root)
	defer unix.Close(parent)
	var info unix.Stat_t
	err = unix.Fstatat(parent, name, &info, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		// A previous attempt may have been interrupted after staging.
		if err := unix.Fstatat(parent, stage, &info, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return errors.New("file_unavailable")
		}
		if !maintenanceIdentity(info, item) {
			return errors.New("file_identity_changed")
		}
		if err := unix.Unlinkat(parent, stage, 0); err != nil {
			return errors.New("unlink_failed")
		}
		return unix.Fsync(parent)
	}
	if err != nil {
		return errors.New("file_unavailable")
	}
	if !maintenanceIdentity(info, item) {
		return errors.New("file_identity_changed")
	}
	if err := unix.Renameat2(parent, name, parent, stage, unix.RENAME_NOREPLACE); err != nil {
		return errors.New("capture_failed")
	}
	if err := unix.Fsync(parent); err != nil {
		return errors.New("capture_sync_failed")
	}
	var staged unix.Stat_t
	if err := unix.Fstatat(parent, stage, &staged, unix.AT_SYMLINK_NOFOLLOW); err != nil || !maintenanceIdentity(staged, item) {
		_ = unix.Renameat2(parent, stage, parent, name, unix.RENAME_NOREPLACE)
		return errors.New("file_identity_changed")
	}
	if err := unix.Unlinkat(parent, stage, 0); err != nil {
		return errors.New("unlink_failed")
	}
	return unix.Fsync(parent)
}

func restoreMaintenanceStage(item maintenancePath, stage string) error {
	root, parent, name, err := maintenanceParent(item)
	if err != nil {
		return err
	}
	defer unix.Close(root)
	defer unix.Close(parent)
	var info unix.Stat_t
	if err := unix.Fstatat(parent, name, &info, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		if maintenanceIdentity(info, item) {
			return nil
		}
		return errors.New("file_identity_changed")
	}
	if err := unix.Fstatat(parent, stage, &info, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return errors.New("file_unavailable")
	}
	if !maintenanceIdentity(info, item) {
		return errors.New("file_identity_changed")
	}
	if err := unix.Renameat2(parent, stage, parent, name, unix.RENAME_NOREPLACE); err != nil {
		return errors.New("restore_failed")
	}
	return unix.Fsync(parent)
}
