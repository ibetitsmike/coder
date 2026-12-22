package agentproc

import (
	"os"
	"strconv"
	"strings"
)

// forkGroupHasLiveMember reports whether a process of group pgid is not a
// zombie. An exited process of the group stays in it until it is reaped,
// and an agent that runs as PID 1 may never reap it. When /proc cannot be
// read the group counts as alive.
func forkGroupHasLiveMember(pgid int) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return true
	}
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		state, pgrp, ok := forkParseStat(string(stat))
		if ok && pgrp == pgid && state != "Z" && state != "X" {
			return true
		}
	}
	return false
}

// forkParseStat returns the state and the process group of a
// /proc/<pid>/stat line. The command name can hold spaces and parentheses,
// so the fields are read after the last ')'.
func forkParseStat(stat string) (state string, pgrp int, ok bool) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return "", 0, false
	}
	// state, ppid, pgrp.
	fields := strings.Fields(stat[i+1:])
	if len(fields) < 3 {
		return "", 0, false
	}
	pgrp, err := strconv.Atoi(fields[2])
	if err != nil {
		return "", 0, false
	}
	return fields[0], pgrp, true
}
