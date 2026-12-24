package main

import "syscall"

func diskSpace(dir string) (disk, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return disk{}, err
	}
	return newDisk(st.Blocks, st.Bfree, st.Bavail, uint64(st.Bsize)), nil
}
