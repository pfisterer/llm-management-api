package agent

import (
	"runtime"
	"time"

	"golang.org/x/sys/unix"
)

// fileTimes are a file's atime and birth (statx; its ctime where the file system has no birth time).
func fileTimes(path string) (atime, born time.Time, ok bool) {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW|unix.AT_STATX_DONT_SYNC, unix.STATX_ATIME|unix.STATX_BTIME|unix.STATX_CTIME, &st); err != nil {
		return time.Time{}, time.Time{}, false
	}
	born = time.Unix(st.Ctime.Sec, int64(st.Ctime.Nsec))
	if st.Mask&unix.STATX_BTIME != 0 {
		born = time.Unix(st.Btime.Sec, int64(st.Btime.Nsec))
	}
	return time.Unix(st.Atime.Sec, int64(st.Atime.Nsec)), born, true
}

// lowerPriority puts the calling goroutine on its own thread at the lowest CPU priority (nice 19) and in the idle I/O class, so the scan only uses what the Samba server leaves. The thread is never handed back (no UnlockOSThread): it ends with the goroutine, and the priorities with it.
func lowerPriority() {
	runtime.LockOSThread()
	tid := unix.Gettid()
	_ = unix.Setpriority(unix.PRIO_PROCESS, tid, 19)
	const ioprioWhoProcess, ioprioClassIdle, ioprioClassShift = 1, 3, 13
	_, _, _ = unix.Syscall(unix.SYS_IOPRIO_SET, ioprioWhoProcess, uintptr(tid), ioprioClassIdle<<ioprioClassShift)
}
