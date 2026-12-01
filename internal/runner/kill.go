package runner

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// KillUser SIGKILLs every process owned by uid. Build commands can escape
// their process group (setsid, double forks); this removes anything they left
// behind. It refuses to target the caller's own uid.
func KillUser(uid int) (int, error) {
	if uid == os.Getuid() || uid == 0 {
		return 0, fmt.Errorf("refusing to kill processes of uid %d", uid)
	}
	dirs, err := filepath.Glob("/proc/[0-9]*")
	if err != nil {
		return 0, err
	}
	killed := 0
	for _, dir := range dirs {
		pid, err := strconv.Atoi(filepath.Base(dir))
		if err != nil || pid == os.Getpid() {
			continue
		}
		uidOf, state := procStatus(dir)
		if uidOf != uid || state == "Z" {
			continue // zombies are already dead; init reaps them
		}
		if err := syscall.Kill(pid, syscall.SIGKILL); err == nil {
			killed++
		}
	}
	return killed, nil
}

// procStatus returns the real uid (or -1) and state letter of a /proc/<pid> entry.
func procStatus(dir string) (uid int, state string) {
	uid = -1
	f, err := os.Open(filepath.Join(dir, "status"))
	if err != nil {
		return uid, ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if rest, ok := strings.CutPrefix(line, "State:"); ok {
			if fields := strings.Fields(rest); len(fields) > 0 {
				state = fields[0]
			}
		} else if rest, ok := strings.CutPrefix(line, "Uid:"); ok {
			if fields := strings.Fields(rest); len(fields) > 0 {
				if n, err := strconv.Atoi(fields[0]); err == nil {
					uid = n
				}
			}
			return uid, state
		}
	}
	return uid, state
}
