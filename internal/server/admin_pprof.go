package server

import (
	"bytes"
	"net/http"
	"runtime"
	"runtime/pprof"
	"strconv"
	"time"

	"github.com/moooyo/goby/internal/identity"
)

const (
	pprofDefaultCPUSeconds = 5
	pprofMinCPUSeconds     = 1
	pprofMaxCPUSeconds     = 30
)

func (s *Server) adminObservabilityPprof(w http.ResponseWriter, r *http.Request) {
	principal := observabilityPrincipal(r)
	if err := s.checkObservabilityAdministrator(r.Context(), principal, identity.AdministratorNative); err != nil {
		s.observabilityError(w, r, err, true)
		return
	}

	profile := r.PathValue("profile")
	switch profile {
	case "cpu":
		s.serveCPUProfile(w, r)
	case "heap", "allocs", "goroutine", "block", "mutex", "threadcreate":
		s.serveLookupProfile(w, r, profile)
	default:
		apiError(w, r, http.StatusNotFound, "unknown_profile", "The requested profile is not supported.")
	}
}

func (s *Server) serveCPUProfile(w http.ResponseWriter, r *http.Request) {
	values, err := observabilityQuery(r, "seconds")
	if err != nil {
		apiError(w, r, http.StatusBadRequest, "invalid_query", "CPU profile accepts only an optional integer seconds parameter between 1 and 30.")
		return
	}
	seconds := pprofDefaultCPUSeconds
	if entries, present := values["seconds"]; present {
		parsed, err := strconv.Atoi(entries[0])
		if err != nil || strconv.Itoa(parsed) != entries[0] || parsed < pprofMinCPUSeconds || parsed > pprofMaxCPUSeconds {
			apiError(w, r, http.StatusBadRequest, "invalid_query", "CPU profile seconds must be an integer between 1 and 30.")
			return
		}
		seconds = parsed
	}

	if s.observability == nil || !s.observability.cpuProfileActive.CompareAndSwap(false, true) {
		apiError(w, r, http.StatusConflict, "profile_in_progress", "Another CPU profile capture is already running.")
		return
	}
	defer s.observability.cpuProfileActive.Store(false)

	var buf bytes.Buffer
	if err := pprof.StartCPUProfile(&buf); err != nil {
		apiError(w, r, http.StatusConflict, "profile_in_progress", "CPU profiling could not be started.")
		return
	}

	timer := time.NewTimer(time.Duration(seconds) * time.Second)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-r.Context().Done():
		pprof.StopCPUProfile()
		return
	}
	pprof.StopCPUProfile()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="goby-cpu.pprof"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) serveLookupProfile(w http.ResponseWriter, r *http.Request, name string) {
	allowed := []string{"debug"}
	if name == "heap" {
		allowed = append(allowed, "gc")
	}
	values, err := observabilityQuery(r, allowed...)
	if err != nil {
		apiError(w, r, http.StatusBadRequest, "invalid_query", "Invalid profile query parameters.")
		return
	}
	debug := 0
	if entries, present := values["debug"]; present {
		parsed, err := strconv.Atoi(entries[0])
		if err != nil || strconv.Itoa(parsed) != entries[0] || parsed < 0 || parsed > 2 {
			apiError(w, r, http.StatusBadRequest, "invalid_query", "Profile debug level must be 0, 1, or 2.")
			return
		}
		debug = parsed
	}
	if entries, present := values["gc"]; present {
		if entries[0] != "0" && entries[0] != "1" {
			apiError(w, r, http.StatusBadRequest, "invalid_query", "Heap profile gc parameter must be 0 or 1.")
			return
		}
		if entries[0] == "1" {
			runtime.GC()
		}
	}

	prof := pprof.Lookup(name)
	if prof == nil {
		apiError(w, r, http.StatusNotFound, "unknown_profile", "The requested profile is not available.")
		return
	}
	var buf bytes.Buffer
	if err := prof.WriteTo(&buf, debug); err != nil {
		apiError(w, r, http.StatusInternalServerError, "profile_failed", "The requested profile could not be generated.")
		return
	}
	if debug > 0 {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="goby-`+name+`.pprof"`)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}
