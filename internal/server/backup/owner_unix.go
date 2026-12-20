//go:build unix

package backup

import (
	"io/fs"
	"os"
	"syscall"
)

// matchOwner gives everything under dir the owner of dataDir when this
// process runs as root and dataDir belongs to someone else. A restore run
// with sudo for a server that runs as its own user (systemd User=nex) would
// otherwise leave root-owned files the server cannot open.
func matchOwner(dataDir, dir string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	fi, err := os.Stat(dataDir)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid == 0 {
		return nil
	}
	uid, gid := int(st.Uid), int(st.Gid)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return fs.WalkDir(root.FS(), ".", func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return root.Lchown(p, uid, gid)
	})
}
