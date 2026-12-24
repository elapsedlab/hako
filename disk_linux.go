package main

import "syscall"

func diskSpace(dir string) (disk, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return disk{}, err
	}
	return newDisk(st.Blocks, st.Bfree, st.Bavail, unit(int64(st.Bsize), int64(st.Frsize))), nil
}

// unit returns the size of the blocks that statfs counts: frsize. bsize is
// only the preferred size for reading and writing. They are the same on most
// disks, but Docker Desktop's shared folders have 1 MiB and 4 KiB.
func unit(bsize, frsize int64) uint64 {
	if frsize > 0 {
		return uint64(frsize)
	}
	return uint64(bsize)
}
