# Native HLS startup recovery

macOS Safari's native media element does not necessarily request an initial
media playlist again after a `503`, even if the original URL remains valid.
`MediaError` does not expose the HTTP status, and a successful `HEAD` can only
show that a resource is still addressable. Neither is evidence for an automatic
retry. The Goby player uses a one-shot server receipt to recover this specific
startup failure. Normal startup adds no HTTP requests.

## Negotiation and claim

The Web player declares `GobyNativeHLSStartupRecoveryV1` in
`DeviceProfile.DeclaredFeatures` when it will use native HLS in desktop Safari.
The server can return an optional `GobyNativeHLSStartupRecovery` object with a
`ClaimUrl` on the selected transcoding source. The first version is limited to
finite single-rendition file-video MPEG-TS `hls2` using one whole producer, with
no in-manifest text or burn-in. The source must qualify for the existing native
external-text negotiation (at least one eligible embedded text track, even when
subtitles are off). This keeps subtitle preparation independent from A/V. MSE,
direct playback, audio, live sources, fMP4, generated windows, and mobile Safari
do not use this recovery path.

An eligible `PlaybackInfo` response binds the opaque `GobyHlsStartupAttempt`
query value to its issued master and the one unbound primary media playlist.
The value is not passed to subtitle URLs or producer-bound segments. The offer
is not itself a receipt. Only the exact clean first accounting timeout of that
primary GET can create a six-second claim window: no job was accepted, ownership
was successfully released, and the original registration and permission remain
valid. A legacy alias, a hard cache or cleanup failure, an expired or stale
attempt, or a duplicate timeout does not create another receipt. A new prepared
startup replaces the old attempt even if its canonical play and HLS registration
are reused. An overlapping recovery negotiation superseded on the same canonical
play returns `409 playback_negotiation_superseded` without a media URL; an
ordinary negotiation ineligible for recovery retains its normal media response.
A producer record from an obsolete or failed admission does not count as an
attached producer for the replacement's startup.

Use the supplied same-origin path exactly:

```text
POST /emby/Videos/{Id}/hls2/{PlaylistId}/startup-recovery/{AttemptId}
```

Send the usual authenticated `X-Emby-Authorization` device and token header, no
query parameters, and an empty body. Do not copy credentials from the playlist.
A grant is `200`, `Cache-Control: no-store`, and JSON `{"RetryAfterMs":1000}`.
A request without a live, unused, matching receipt receives `404`; fresh
authentication, policy, and resource checks may fail independently. After opening
and closing the source, the server rechecks current credential, catalog,
playback, and conversion authority in a short transaction with no file I/O. It
consumes the receipt once under that authority and the current startup and Stop
checks. A claim does not start a producer, reserve a media slot, extend the media
lease, or bypass subsequent authorization or admission. A Stop or revocation
after a grant still fences the next actual media GET.

## First media playlist after a grant

After the original primary GET attaches the next whole producer, the server
may briefly wait for that producer's growing `EVENT` playlist to cover more
media beyond the requested start. It uses the contiguous, published `EXTINF`
durations and returns immediately once they cover three target durations after
that start, or when the producer actually publishes `ENDLIST`. The optional wait
has one shared 450 ms limit from the first valid snapshot and cannot extend the
original receipt window. Parallel initial GETs share that limit; later reloads
cannot restart it. At expiry the current valid snapshot is served through the
same source and policy checks. No extra HTTP request, new producer, guessed
segment, or synthesized `ENDLIST` is needed. A normal startup, unclaimed
receipt, bound segment, master, or `HEAD` does not use this wait.

## Three-second segment pilot

`GOBY_NATIVE_HLS_3S_PILOT` defaults to `false`. Enable it only in an isolated
instance for comparison against the same build with the setting off. At
`PlaybackInfo`, the server may replace a six-second plan with a three-second
plan when the existing native recovery offer is eligible, the start is zero,
and the already selected video path re-encodes H.264 in software without
hardware decoding or processing. A file must be no longer than 90 minutes and
its estimated complete manifest, including escaped, producer-bound delivery
URLs, must fit within seven eighths of the existing 1 MiB rewrite limit.
Otherwise the server keeps the original plan. It does not force conversion or
change client-declared segment lengths other than six seconds.

An eligible normal start uses three-second segments too. The registered plan
sets both encoder keyframe timing and muxer segment length; a claim, playlist
reload, or segment GET never selects a different plan. The start position,
codec and quality choices, subtitle delivery, authorization, and recovery time
limits are unchanged. The optional coverage wait still uses actual `EXTINF`
and three actual target durations. A shorter target is not a guarantee of any
particular Safari buffer depth or total startup latency.

Video copy, resume from a nonzero start, MSE, hardware-assisted paths, and other
outputs retain the original negotiation. Unset the variable or set it to `false`
and restart the isolated instance to remove pilot admission; no existing URL
is repurposed for a different segmentation.

## Player behavior

Only the current playback's eligible pre-metadata error can trigger a claim.
The player waits one second after a grant, then removes and reassigns the exact
original master and calls `load()` on the existing video element. It does not
negotiate a second play session, mute to bypass autoplay policy, or change
source position, quality, audio or subtitle selection. It preserves current
pause intent and uses the existing finite-HLS position check to wait for the
requested source time. WebKit's initial seek on the reselected resource can
provide current data at the target without a separate `seeked` event. Readiness
requires a settled media clock and current frame data. If WebKit's seekable
ranges do not include the target after reselection, buffer coverage at that
settled target can establish readiness; it does not authorize another seek. An autoplay
rejection prompts for a click as usual.

The automatic operation is bounded to six seconds from the first native error.
A local Stop, exit, play replacement, seek during recovery, or authentication
change cancels pending automatic work. Failure or expiry returns to the manual
retry UI. A second native error gives a generic restart failure, not a diagnosis
of persistent accounting. One reselection can cause multiple native HTTP GETs;
that is not a second automatic attempt. For server-side correlation, see
[Playback diagnostics](../development/observability.md).
