package maintenance

import (
	"os"
	"path/filepath"
	"sort"
	"syscall"
)

// Disk is one filesystem: how big it is and what is left.
type Disk struct {
	Path  string `json:"path"`
	Total int64  `json:"total"`
	Free  int64  `json:"free"`
}

// Usage is what a folder holds on disk.
type Usage struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// DiskOf measures the filesystem path is on. Free is what an unprivileged
// process may still write (Bavail), the number that hits zero first.
func DiskOf(path string) (Disk, bool) {
	var st syscall.Statfs_t
	if syscall.Statfs(path, &st) != nil {
		return Disk{Path: path}, false
	}
	return Disk{Path: path, Total: int64(st.Blocks) * int64(st.Bsize), Free: int64(st.Bavail) * int64(st.Bsize)}, true
}

// skipped are never walked: they are the kernel's, not the disk's, and
// walking /proc counts every process's memory as files.
var skipped = map[string]bool{"/proc": true, "/sys": true, "/dev": true, "/run": true}

// walker sums what folders hold on disk, staying on one filesystem: a
// mounted backup disk under /mnt would otherwise be blamed on the root
// filesystem it does not fill.
type walker struct {
	dev        uint64
	depth      int
	found      []Usage
	unreadable int
}

// allocated is what a file takes on disk, by its blocks: a sparse file
// (a VM's image, docker's) is counted by what it holds, not its length.
func allocated(fi os.FileInfo) (int64, uint64, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fi.Size(), 0, false
	}
	return int64(st.Blocks) * 512, uint64(st.Dev), true
}

func (w *walker) walk(path string, level int) int64 {
	ents, err := os.ReadDir(path)
	if err != nil {
		w.unreadable++
		return 0
	}
	var sum int64
	for _, e := range ents {
		p := filepath.Join(path, e.Name())
		if skipped[p] {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		size, dev, ok := allocated(fi)
		if ok && dev != w.dev {
			continue
		}
		sum += size
		if fi.IsDir() {
			sum += w.walk(p, level+1)
		}
	}
	if level > 0 && level <= w.depth {
		w.found = append(w.found, Usage{Path: path, Bytes: sum})
	}
	return sum
}

// Survey walks root and returns the biggest folders down to depth levels
// under it, biggest first, at most n of them, with the total and how many
// folders could not be read (a process that is not root meets many).
func Survey(root string, depth, n int) (top []Usage, total int64, unreadable int) {
	fi, err := os.Lstat(root)
	if err != nil {
		return []Usage{}, 0, 1
	}
	_, dev, _ := allocated(fi)
	w := &walker{dev: dev, depth: depth}
	total = w.walk(root, 0)
	sort.Slice(w.found, func(i, j int) bool { return w.found[i].Bytes > w.found[j].Bytes })
	if len(w.found) > n {
		w.found = w.found[:n]
	}
	if w.found == nil {
		w.found = []Usage{}
	}
	return w.found, total, w.unreadable
}

// Size is what path holds, on its own filesystem; -1 when it is not there.
func Size(path string) int64 {
	fi, err := os.Lstat(path)
	if err != nil {
		return -1
	}
	size, dev, _ := allocated(fi)
	if !fi.IsDir() {
		return size
	}
	w := &walker{dev: dev}
	return size + w.walk(path, 1)
}

// Sizes measures each path that exists, biggest first.
func Sizes(paths []string) []Usage {
	out := []Usage{}
	for _, p := range paths {
		if b := Size(p); b >= 0 {
			out = append(out, Usage{Path: p, Bytes: b})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Bytes > out[j].Bytes })
	return out
}

// freeOn sums what is free on the distinct filesystems of paths: a step's
// effect is measured as what it gave back to the disks, whatever its
// tool says it reclaimed.
func freeOn(paths ...string) int64 {
	seen := map[int64]bool{}
	var sum int64
	for _, p := range paths {
		var st syscall.Statfs_t
		if syscall.Statfs(p, &st) != nil {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		_, dev, _ := allocated(fi)
		if seen[int64(dev)] {
			continue
		}
		seen[int64(dev)] = true
		sum += int64(st.Bavail) * int64(st.Bsize)
	}
	return sum
}
