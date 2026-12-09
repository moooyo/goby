package library

import "github.com/moooyo/goby/internal/library/playstate"

// Emby progress event hints supplement the existing authoritative report.
// Unknown hints retain their historical behavior and do not create a new
// client sequence or change the report's database-lock processing order.
func playbackReportPaused(event, hint string, paused bool) bool {
	return playstate.ResolvePaused(event, hint, paused)
}
