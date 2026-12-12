package index

import (
	"time"

	"golang.org/x/sys/windows"
)

// WatchLibraries coalesces bursts per library. Only dirty libraries are rescanned.
func (s *Store) WatchLibraries() {
	s.probeWG.Add(1)
	go func() {
		defer s.probeWG.Done()
		type watch struct {
			handle windows.Handle
			due    time.Time
		}
		watches := map[string]*watch{}
		defer func() {
			for _, w := range watches {
				windows.FindCloseChangeNotification(w.handle)
			}
		}()
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-s.probeStop:
				return
			case now := <-ticker.C:
				enabled := map[string]bool{}
				for _, lib := range s.Libraries() {
					if !lib.Enabled {
						continue
					}
					enabled[lib.ID] = true
					w := watches[lib.ID]
					if w == nil {
						h, err := windows.FindFirstChangeNotification(lib.Path, true, windows.FILE_NOTIFY_CHANGE_FILE_NAME|windows.FILE_NOTIFY_CHANGE_DIR_NAME|windows.FILE_NOTIFY_CHANGE_LAST_WRITE|windows.FILE_NOTIFY_CHANGE_SIZE)
						if err != nil {
							// Some network shares don't support change notifications.
							if !lib.Scanning && now.Sub(lib.LastScan) > 10*time.Minute {
								_ = s.RescanLibrary(lib.ID)
							}
							continue
						}
						w = &watch{handle: h}
						watches[lib.ID] = w
						if lib.LastErr != "" {
							w.due = now
						}
					}
					status, err := windows.WaitForSingleObject(w.handle, 0)
					if err == nil && status == windows.WAIT_OBJECT_0 {
						err = windows.FindNextChangeNotification(w.handle)
						w.due = now.Add(4 * time.Second)
					}
					if err != nil {
						windows.FindCloseChangeNotification(w.handle)
						delete(watches, lib.ID)
						continue
					}
					if !lib.Scanning && ((!w.due.IsZero() && !now.Before(w.due)) || now.Sub(lib.LastScan) > time.Hour) {
						w.due = time.Time{}
						_ = s.RescanLibrary(lib.ID)
					}
				}
				for id, w := range watches {
					if !enabled[id] {
						windows.FindCloseChangeNotification(w.handle)
						delete(watches, id)
					}
				}
			}
		}
	}()
}
