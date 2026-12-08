package main

import (
	"fmt"
	"strings"
)

func parseProcStatPPid(stat string) (int, bool) {
	closeIdx := strings.LastIndex(stat, ")")
	if closeIdx < 0 {
		return 0, false
	}
	rest := strings.TrimSpace(stat[closeIdx+1:])
	fields := strings.Fields(rest)
	if len(fields) < 2 {
		return 0, false
	}
	ppid, err := atoi(fields[1])
	if err != nil {
		return 0, false
	}
	return ppid, true
}

func atoi(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("not int")
		}
		n = n*10 + int(c-'0')
	}
	return n, nil
}
