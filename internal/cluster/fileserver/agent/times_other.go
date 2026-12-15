//go:build !linux && !darwin

package agent

import "time"

// fileTimes is not available here: no file counts as read.
func fileTimes(string) (atime, born time.Time, ok bool) { return time.Time{}, time.Time{}, false }

func lowerPriority() {}
