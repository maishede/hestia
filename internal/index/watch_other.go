//go:build !windows

package index

import "time"

func (s *Store) WatchLibraries() {
	s.probeWG.Add(1)
	go func() {
		defer s.probeWG.Done()
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-s.probeStop:
				return
			case <-ticker.C:
				s.RescanAll()
			}
		}
	}()
}
