package bandwidth

import "time"

// Stats contains only aggregate byte counters and rates over the last second.
// Background is included in download, not added to it.
type Stats struct {
	DownloadBytes   int64 `json:"download_bytes"`
	BackgroundBytes int64 `json:"background_bytes"`
	UploadBytes     int64 `json:"upload_bytes"`
	DownloadBPS     int64 `json:"download_bytes_per_second"`
	BackgroundBPS   int64 `json:"background_bytes_per_second"`
	UploadBPS       int64 `json:"upload_bytes_per_second"`
}

type counts struct{ download, background, upload int64 }
type sample struct {
	slot int64
	counts
}
type meter struct {
	total  counts
	window [10]sample
}

func (m *meter) record(now time.Time, f Flow, size int) {
	slot := now.UnixMilli() / 100
	s := &m.window[slot%10]
	if s.slot != slot {
		*s = sample{slot: slot}
	}
	n := int64(size)
	if f.Upload {
		m.total.upload += n
		s.upload += n
	} else {
		m.total.download += n
		s.download += n
		if f.Background {
			m.total.background += n
			s.background += n
		}
	}
}

func (m *Manager) Stats() Stats {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.meter.total
	stats := Stats{DownloadBytes: t.download, BackgroundBytes: t.background, UploadBytes: t.upload}
	slot := time.Now().UnixMilli() / 100
	for _, s := range m.meter.window {
		if slot-s.slot >= 0 && slot-s.slot < 10 {
			stats.DownloadBPS += s.download
			stats.BackgroundBPS += s.background
			stats.UploadBPS += s.upload
		}
	}
	return stats
}
