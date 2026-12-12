package server

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/battlewithbytes/pve-appstore/internal/engine"
)

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// writeEngineError writes an engine lifecycle error. A busy install/stack and a
// refused destructive operation are 409 Conflict with a machine-readable code;
// anything else keeps the old 400 behaviour.
func writeEngineError(w http.ResponseWriter, err error) {
	var busy *engine.ErrBusy
	var refused *engine.ErrRefused
	switch {
	case errors.As(err, &busy):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "busy"})
	case errors.As(err, &refused):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "refused"})
	default:
		writeError(w, http.StatusBadRequest, err.Error())
	}
}
