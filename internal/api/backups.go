package api

import (
	"net/http"
)

// getBackups is Settings → Backups: the snapshots kept and the last error.
func (s *Server) getBackups(w http.ResponseWriter, r *http.Request) {
	st, err := s.Snapshots.Status()
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// takeSnapshot takes a snapshot now, e.g. before an upgrade.
func (s *Server) takeSnapshot(w http.ResponseWriter, r *http.Request) {
	if s.Snapshots == nil {
		writeError(w, http.StatusConflict, "snapshots are off: set SNAPSHOT_EVERY to turn them on")
		return
	}
	snap, err := s.Snapshots.Take(r.Context())
	if err != nil {
		s.Log.Error("taking a database snapshot", "err", err)
		writeError(w, http.StatusInternalServerError, "the snapshot failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, snap)
}
