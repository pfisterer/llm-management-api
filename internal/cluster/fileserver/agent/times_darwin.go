package agent

import (
	"os"
	"syscall"
	"time"
)

// fileTimes are a file's atime and birth; on macOS only for the tests, the agent runs on Linux.
func fileTimes(path string) (atime, born time.Time, ok bool) {
	fi, err := os.Lstat(path)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	return time.Unix(st.Atimespec.Unix()), time.Unix(st.Birthtimespec.Unix()), true
}

func lowerPriority() {}
