package playstate

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func ptr[T any](v T) *T { return &v }

func TestOwnerAndReferenceValidation(t *testing.T) {
	if !ValidOwner(Owner{UserID: "u1", SessionID: "s1", DeviceID: "d1"}) {
		t.Fatal("valid user owner rejected")
	}
	if !ValidOwner(Owner{ApplicationKey: true, SessionID: "cred1", ApplicationClientID: "client1", DeviceID: "d1"}) {
		t.Fatal("valid application key owner rejected")
	}
	for _, bad := range []Owner{
		{},
		{UserID: "u1", SessionID: "", DeviceID: "d1"},
		{UserID: "u1", SessionID: "s1", ApplicationClientID: "client1"},
		{ApplicationKey: true, UserID: "u1", SessionID: "cred1", ApplicationClientID: "c1"},
		{ApplicationKey: true, SessionID: "cred1", ApplicationClientID: ""},
		{UserID: "u\x001", SessionID: "s1"},
		{UserID: "u1", SessionID: "s1", DeviceID: strings.Repeat("d", MaxClientReferenceBytes+1)},
		{UserID: "u1", SessionID: string([]byte{0xff})},
	} {
		if ValidOwner(bad) {
			t.Errorf("invalid owner accepted: %+v", bad)
		}
	}

	if !ValidClientReference("play_abc123") || !IsReservedReference("play_abc123") {
		t.Fatal("expected valid reserved play_ reference")
	}
	if !ValidClientReference("client-nonce-1") || IsReservedReference("client-nonce-1") {
		t.Fatal("expected valid non-reserved client reference")
	}
	for _, badRef := range []string{"", "   ", "bad\nref", "bad\x00ref", strings.Repeat("a", MaxClientReferenceBytes+1), string([]byte{0xff})} {
		if ValidClientReference(badRef) {
			t.Errorf("invalid client reference accepted: %q", badRef)
		}
	}
}

func TestCanonicalEventResolvePausedAndTerminalStates(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"started", EventStarted},
		{"  PROGRESS ", EventProgress},
		{"Ping", EventPing},
		{"STOPPED", EventStopped},
	} {
		got, err := CanonicalEvent(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("CanonicalEvent(%q) = (%q, %v), want %q", tc.in, got, err, tc.want)
		}
	}
	if _, err := CanonicalEvent("Resume"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for unknown event, got %v", err)
	}

	for _, tc := range []struct {
		event, hint  string
		paused, want bool
	}{
		{EventProgress, "Pause", false, true},
		{EventProgress, "unpause", true, false},
		{EventProgress, "TimeUpdate", true, true},
		{EventProgress, "Seek", false, false},
		{EventStarted, "Pause", false, false},
		{EventPing, "Unpause", true, true},
	} {
		if got := ResolvePaused(tc.event, tc.hint, tc.paused); got != tc.want {
			t.Errorf("ResolvePaused(%q, %q, %v) = %v, want %v", tc.event, tc.hint, tc.paused, got, tc.want)
		}
	}

	if !IsTerminalState(StateStopped) || !IsTerminalState(StateExpired) {
		t.Fatal("Stopped and Expired must be terminal")
	}
	for _, active := range []string{StatePrepared, StatePlaying, StatePaused, ""} {
		if IsTerminalState(active) {
			t.Errorf("%q should not be terminal", active)
		}
	}
}

func TestResumeBucketStopPositionAndPredictFlush(t *testing.T) {
	sec := TicksPerSecond
	for _, tc := range []struct {
		name                             string
		position, duration, wantPosition int64
		completed                        bool
		wantBucket                       int
	}{
		{"before minimum", 11 * sec, 600 * sec, 0, false, 0},
		{"at minimum", 12 * sec, 600 * sec, 12 * sec, false, 1},
		{"below completion", 539 * sec, 600 * sec, 539 * sec, false, 1},
		{"at completion", 540 * sec, 600 * sec, 0, true, 2},
		{"at end", 600 * sec, 600 * sec, 0, true, 2},
		{"short media", 50 * sec, 119 * sec, 0, false, 0},
		{"unknown duration", 0, 0, 0, false, 0},
		{"large partial", math.MaxInt64 / 2, math.MaxInt64, math.MaxInt64 / 2, false, 1},
		{"large completed", math.MaxInt64, math.MaxInt64, 0, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pos, done := StopPosition(tc.position, tc.duration)
			if pos != tc.wantPosition || done != tc.completed {
				t.Errorf("StopPosition = (%d, %v), want (%d, %v)", pos, done, tc.wantPosition, tc.completed)
			}
			if b := ResumeBucket(tc.position, tc.duration); b != tc.wantBucket {
				t.Errorf("ResumeBucket = %d, want %d", b, tc.wantBucket)
			}
		})
	}

	dur := 300 * sec // 2% = 6s, 90% = 270s
	if PredictTimeUpdateFlush(10*sec, dur, ptr(15*sec)) {
		t.Fatal("expected 5s in-bucket delta to coalesce")
	}
	if !PredictTimeUpdateFlush(10*sec, dur, ptr(25*sec)) {
		t.Fatal("expected 15s delta to flush")
	}
	if !PredictTimeUpdateFlush(5*sec, dur, ptr(7*sec)) {
		t.Fatal("expected 0->1 bucket crossing to flush")
	}
	if !PredictTimeUpdateFlush(269*sec, dur, ptr(271*sec)) {
		t.Fatal("expected 1->2 bucket crossing to flush")
	}
	if !PredictTimeUpdateFlush(10*sec, dur, nil) {
		t.Fatal("expected nil position to flush")
	}
}

func TestShouldCoalesceProgressUserData(t *testing.T) {
	sec := TicksPerSecond
	dur := 600 * sec
	prevState := PlayerState{AudioStreamIndex: ptr(1), SubtitleStreamIndex: ptr(2)}

	// Happy path: Playing -> Playing, TimeUpdate, <15s delta, same bucket, same streams.
	if !ShouldCoalesceProgressUserData(EventProgress, "TimeUpdate", StatePlaying, StatePlaying, false,
		&PlayerStateUpdate{AudioStreamIndex: ptr(1)}, prevState, 105*sec, dur, 100*sec) {
		t.Fatal("expected TimeUpdate within delta and bucket to coalesce")
	}
	// Stream change forces flush.
	if ShouldCoalesceProgressUserData(EventProgress, "TimeUpdate", StatePlaying, StatePlaying, false,
		&PlayerStateUpdate{SubtitleStreamIndex: ptr(3)}, prevState, 105*sec, dur, 100*sec) {
		t.Fatal("stream change must prevent coalescing")
	}
	// State transition (Paused) forces flush.
	if ShouldCoalesceProgressUserData(EventProgress, "TimeUpdate", StatePlaying, StatePaused, false,
		nil, prevState, 105*sec, dur, 100*sec) {
		t.Fatal("pause transition must prevent coalescing")
	}
	// First play count forces flush.
	if ShouldCoalesceProgressUserData(EventProgress, "TimeUpdate", StatePlaying, StatePlaying, true,
		nil, prevState, 105*sec, dur, 100*sec) {
		t.Fatal("countNow must prevent coalescing")
	}
}

func TestComputeTransitionAndApplyProgressUserData(t *testing.T) {
	sec := TicksPerSecond
	dur := 600 * sec

	// Started from Prepared counts play and clamps reported position.
	res := ComputeTransition(TransitionInput{
		Event:                 EventStarted,
		CurrentState:          StatePrepared,
		ItemDurationTicks:     dur,
		ReportedPositionTicks: ptr(999 * sec),
	})
	if res.NextState != StatePlaying || res.NextPositionTicks != dur || res.NextDurationTicks != dur || !res.CountNow || !res.Counted {
		t.Fatalf("Started transition = %+v", res)
	}

	// Dynamic session keeps duration=0 and unclamped position.
	dyn := ComputeTransition(TransitionInput{
		Event:                 EventProgress,
		CurrentState:          StatePlaying,
		AlreadyCounted:        true,
		IsDynamic:             true,
		ItemDurationTicks:     dur,
		ReportedPositionTicks: ptr(999 * sec),
		IsPaused:              true,
	})
	if dyn.NextState != StatePaused || dyn.NextDurationTicks != 0 || dyn.NextPositionTicks != 999*sec || dyn.CountNow || !dyn.Counted {
		t.Fatalf("Dynamic transition = %+v", dyn)
	}

	// Ping preserves existing state and position even if ReportedPositionTicks is provided.
	ping := ComputeTransition(TransitionInput{
		Event:                 EventPing,
		CurrentState:          StatePaused,
		CurrentPositionTicks:  42 * sec,
		AlreadyCounted:        true,
		ItemDurationTicks:     dur,
		ReportedPositionTicks: ptr(100 * sec),
	})
	if ping.NextState != StatePaused || ping.NextPositionTicks != 42*sec || ping.CountNow {
		t.Fatalf("Ping transition = %+v", ping)
	}

	// Stopped with completion threshold marks Played and clears position; PlayCount saturates at MaxInt32.
	ud := ApplyProgressUserData(UserDataProgress{PlayCount: math.MaxInt32}, EventStopped, true, 540*sec, dur)
	if !ud.Played || ud.PlaybackPositionTicks != 0 || ud.PlayCount != math.MaxInt32 {
		t.Fatalf("ApplyProgressUserData completion = %+v", ud)
	}
	// Stopped in middle preserves resumable position.
	ud2 := ApplyProgressUserData(UserDataProgress{PlayCount: 2}, EventStopped, false, 120*sec, dur)
	if ud2.Played || ud2.PlaybackPositionTicks != 120*sec || ud2.PlayCount != 2 {
		t.Fatalf("ApplyProgressUserData partial = %+v", ud2)
	}
}

func TestValidatedStopAndTerminalWitnessAndSupportsUserData(t *testing.T) {
	owner := Owner{UserID: "u1", SessionID: "s1", DeviceID: "d1"}
	stop, err := NewValidatedStop(owner, "play_1", "u1", "s1", "d1", false, "", "item1", "mediasource_item1", true)
	if err != nil {
		t.Fatalf("NewValidatedStop failed: %v", err)
	}
	if stop.Owner() != owner || stop.PlaySessionID() != "play_1" || stop.ItemID() != "item1" || stop.MediaSourceID() != "mediasource_item1" || !stop.IsDynamic() {
		t.Fatalf("unexpected ValidatedStop fields: %+v", stop)
	}
	if _, err := NewValidatedStop(owner, "play_1", "u2", "s1", "d1", false, "", "item1", "mediasource_item1", false); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("expected ErrIdentityMismatch, got %v", err)
	}

	if !ValidTerminalWitnessArgs(owner, "play_1", "item1", "mediasource_item1") {
		t.Fatal("valid terminal witness args rejected")
	}
	if ValidTerminalWitnessArgs(owner, "play_1", "item1", "") {
		t.Fatal("empty sourceID must fail terminal witness args")
	}

	for _, supported := range []string{"Movie", "Series", "Season", "Episode", "Video", "Audio", "MusicVideo", "MusicAlbum", "MusicArtist", "Playlist", "BoxSet"} {
		if !SupportsUserData(supported) {
			t.Errorf("SupportsUserData(%q) = false", supported)
		}
	}
	if SupportsUserData("Folder") || SupportsUserData("") {
		t.Fatal("unsupported item type accepted")
	}
}

func TestPlayerStateValidationEncodeDecode(t *testing.T) {
	encoded, err := EncodePlayerStateUpdate(nil)
	if err != nil || string(encoded) != "{}" {
		t.Fatalf("nil encode = (%q, %v)", encoded, err)
	}
	state := PlayerState{
		CanSeek: ptr(false), IsMuted: ptr(false), VolumeLevel: ptr(0),
		AudioStreamIndex: ptr(-1), SubtitleStreamIndex: ptr(0),
		PlayMethod: ptr("DirectPlay"), RepeatMode: ptr("RepeatNone"),
		PlaybackRate: ptr(1.0), Shuffle: ptr(false), SubtitleOffset: ptr(0),
	}
	encoded, err = EncodePlayerStateUpdate(&state)
	if err != nil {
		t.Fatalf("encode valid state: %v", err)
	}
	decoded, err := DecodePlayerState(encoded)
	if err != nil || !reflect.DeepEqual(decoded, state) {
		t.Fatalf("round-trip mismatch: got %+v, err=%v", decoded, err)
	}

	for _, bad := range []PlayerStateUpdate{
		{VolumeLevel: ptr(-1)},
		{VolumeLevel: ptr(101)},
		{AudioStreamIndex: ptr(-2)},
		{SubtitleStreamIndex: ptr(-2)},
		{PlayMethod: ptr("copy")},
		{RepeatMode: ptr("repeatall")},
		{PlaybackRate: ptr(0.0)},
		{PlaybackRate: ptr(10.1)},
		{PlaybackRate: ptr(math.NaN())},
		{PlaybackRate: ptr(math.Inf(1))},
	} {
		if _, err := EncodePlayerStateUpdate(&bad); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("invalid player state %+v returned %v, want ErrInvalidInput", bad, err)
		}
	}

	for _, corrupt := range []string{
		"", "null", "[]", `{"CanSeek":null}`, `{"canseek":true}`, `{"VolumeLevel":101}`,
		`{"PositionTicks":123}`, `{"CanSeek":true} {}`, `{"PlayMethod":"` + strings.Repeat("x", MaxPlayerStateBytes) + `"}`,
	} {
		if _, err := DecodePlayerState([]byte(corrupt)); !errors.Is(err, ErrCorruptState) {
			t.Errorf("corrupt state %q returned %v, want ErrCorruptState", corrupt, err)
		}
	}
}

func TestUserDataPatchValidate(t *testing.T) {
	now := time.Now().UTC()
	valid := UserDataPatch{
		PlaybackPositionTicks: ptr(int64(0)),
		PlayCount:             ptr(3),
		IsFavorite:            ptr(true),
		Played:                ptr(false),
		LastPlayedDate:        &now,
		Rating:                ptr(8.5),
		Likes:                 ptr(true),
		HideFromResume:        ptr(false),
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid patch failed: %v", err)
	}
	badYear := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	badPatches := []UserDataPatch{
		{PlaybackPositionTicks: ptr(int64(-1))},
		{PlayCount: ptr(-1)},
		{LastPlayedDate: &now, ClearLastPlayedDate: true},
		{LastPlayedDate: &badYear},
		{Rating: ptr(-0.1)},
		{Rating: ptr(10.1)},
		{Rating: ptr(math.NaN())},
		{Rating: ptr(math.Inf(1))},
		{Rating: ptr(5.0), ClearRating: true},
		{Likes: ptr(true), ClearLikes: true},
	}
	if strconv.IntSize > 32 {
		badPatches = append(badPatches, UserDataPatch{PlayCount: ptr(int(int64(math.MaxInt32) + 1))})
	}
	for i, bad := range badPatches {
		if err := bad.Validate(); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("badPatches[%d] returned %v, want ErrInvalidInput", i, err)
		}
	}
}

func TestPartitionTimeUpdateBatchConflictFreeAndConcurrent(t *testing.T) {
	type req struct {
		id         string
		playID     string
		userID     string
		itemID     string
		omitExpiry bool
		cancelled  bool
	}
	keyOf := func(r req) TimeUpdateKey {
		return TimeUpdateKey{
			PlaySessionID: r.playID,
			UserID:        r.userID,
			ItemID:        r.itemID,
			OmitExpiry:    r.omitExpiry,
			Cancelled:     r.cancelled,
		}
	}

	pending := []req{
		{id: "1", playID: "p1", userID: "u1", itemID: "i1", omitExpiry: true},
		{id: "2", playID: "p1", userID: "u1", itemID: "i1", omitExpiry: true},  // dup playID -> deferred
		{id: "3", playID: "p2", userID: "u1", itemID: "i1", omitExpiry: true},  // dup (u1,i1) -> deferred
		{id: "4", playID: "p3", userID: "u2", itemID: "i1", omitExpiry: false}, // distinct -> selected, flips AllOmitExpiry=false
		{id: "5", playID: "p4", userID: "u3", itemID: "i2", cancelled: true},   // cancelled -> separated
		{id: "6", playID: "p5", userID: "u4", itemID: "i3", omitExpiry: true},  // exceeds maxBatchSize=2 -> deferred
	}

	res := PartitionTimeUpdateBatch(pending, 2, keyOf)
	if len(res.Batch) != 2 || res.Batch[0].id != "1" || res.Batch[1].id != "4" {
		t.Fatalf("unexpected batch: %+v", res.Batch)
	}
	if res.AllOmitExpiry {
		t.Fatal("expected AllOmitExpiry=false when batch includes omitExpiry=false item")
	}
	if len(res.Cancelled) != 1 || res.Cancelled[0].id != "5" {
		t.Fatalf("unexpected cancelled: %+v", res.Cancelled)
	}
	if len(res.Remaining) != 3 || res.Remaining[0].id != "2" || res.Remaining[1].id != "3" || res.Remaining[2].id != "6" {
		t.Fatalf("unexpected remaining order: %+v", res.Remaining)
	}

	// Second pass drains next conflict-free wave with AllOmitExpiry=true.
	res2 := PartitionTimeUpdateBatch(res.Remaining, 2, keyOf)
	if len(res2.Batch) != 2 || res2.Batch[0].id != "2" || res2.Batch[1].id != "6" || !res2.AllOmitExpiry {
		t.Fatalf("unexpected second wave: %+v", res2)
	}
	if len(res2.Remaining) != 1 || res2.Remaining[0].id != "3" {
		t.Fatalf("unexpected second wave remaining: %+v", res2.Remaining)
	}

	// Concurrent -race safety check across pure stateless helpers.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			items := make([]req, 0, 16)
			for i := 0; i < 16; i++ {
				items = append(items, req{
					id:         fmt.Sprintf("%d-%d", id, i),
					playID:     fmt.Sprintf("p-%d", i%6),
					userID:     fmt.Sprintf("u-%d", i%5),
					itemID:     fmt.Sprintf("i-%d", i%4),
					omitExpiry: i%2 == 0,
				})
			}
			out := PartitionTimeUpdateBatch(items, TimeUpdateMaxBatchSize, keyOf)
			if len(out.Batch) == 0 || len(out.Batch)+len(out.Remaining)+len(out.Cancelled) != len(items) {
				t.Errorf("partition lost items: batch=%d rem=%d cancel=%d total=%d", len(out.Batch), len(out.Remaining), len(out.Cancelled), len(items))
			}
		}(g)
	}
	wg.Wait()
}
