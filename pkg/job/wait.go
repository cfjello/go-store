package job

import (
	"fmt"
	"sync"
)

// addJobWait records an active job wait and rejects actual wait cycles.
func (js *JobService) addJobWait(from, to string) (func(), error) {
	js.waitMu.Lock()
	defer js.waitMu.Unlock()
	seen := make(map[string]bool)
	var reaches func(string) bool
	reaches = func(key string) bool {
		if key == from {
			return true
		}
		if seen[key] {
			return false
		}
		seen[key] = true
		for next := range js.waits[key] {
			if reaches(next) {
				return true
			}
		}
		return false
	}
	if reaches(to) {
		return nil, fmt.Errorf("job wait cycle detected: %q waits for %q", from, to)
	}
	if js.waits == nil {
		js.waits = make(map[string]map[string]int)
	}
	if js.waits[from] == nil {
		js.waits[from] = make(map[string]int)
	}
	js.waits[from][to]++
	var once sync.Once
	return func() {
		once.Do(func() {
			js.waitMu.Lock()
			defer js.waitMu.Unlock()
			js.waits[from][to]--
			if js.waits[from][to] == 0 {
				delete(js.waits[from], to)
			}
			if len(js.waits[from]) == 0 {
				delete(js.waits, from)
			}
		})
	}, nil
}
