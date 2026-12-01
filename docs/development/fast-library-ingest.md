# Fast library ingest

`GOBY_FAST_LIBRARY_INGEST` defaults to `true`, enabling fast catalog publication
for ordinary movie and TV scans (set `GOBY_FAST_LIBRARY_INGEST=false` to restore
synchronous full-probe scanning). Music, mixed libraries,
auxiliary theme and extra media, and the explicit **Refresh media details** task
use their existing probe policy. This feature does not change how a TV layout
identifies series and seasons.

1. The scan accepts the rooted media source, technical playback facts, and
   catalog hierarchy, then publishes each item on its existing transaction
   boundary. It retains the existing subtitle registration path. Normal
   missing-media reconciliation still requires complete rooted observations
   and a fresh proof of absence. Deferred descriptions are not proof of file
   presence or absence.
2. **Import local metadata** verifies pending NFOs in a fenced task after the
   scan completes. **Import local artwork** consumes the independent image
   phase of the same accepted work. A slow, invalid, or stopped artwork task
   does not hold a pending NFO flag. At most one artwork worker can be active;
   when the administrator configures a single generic worker, a running worker
   is not preempted and waiting NFO work gets the next slot before artwork.
   New, changed, or unproven NFOs still require verification. Pending NFOs on
   the item or its ancestors continue to hide it from viewers with applicable
   rating, unrated-item, or tag restrictions. Valid imports and verified
   absence update the permission projection and clear the NFO flag together;
   an invalid observation clears neither. An unchanged rescan retains the
   accepted projection only after a bounded proof of the same winning document,
   source and parent, or continued absence. Artwork and manual overrides do not
   participate in that proof.

   The Goby Web catalog and open series detail revalidate through the normal
   authorized HTTP endpoints on `LibraryChanged` and on socket reconnection.
   Notifications are only invalidation hints, not permission to display an ID.
   Refreshes are coalesced without reloading the document or restarting playback.
3. **Enrich newly scanned metadata** can fill missing TMDB matches after local
   work. Set `GOBY_FAST_LIBRARY_ONLINE_METADATA=true` as a separate opt-in; the
   deployment provider gate, managed internet-provider setting, and TMDB
   credentials must also be enabled. Only known IDs or an exact unique match
   are accepted. Series identity precedes dependent seasons and episodes. The
   task never downloads a subtitle or writes an NFO or image to a media root.
   Online image downloads remain governed by their existing library option.
4. **Index video seek points** builds optional H.264/HEVC evidence from one
   preferred video track in the shared background analysis lane. The private
   cache is source-revision-bound and never changes the original media record,
   playback validators, track selections, or user history. An eligible
   progressive MP4 encode may use the ready result after source authorization;
   the existing bounded restart proof still applies. No playback request
   builds the full index. Original playback and permitted encoding remain
   available without it. Fast ingest does not supply HLS keyframe timelines,
   AV1/AAC joint seek evidence, or new nonzero copy-only plans. Use the explicit
   complete refresh for the original full probe evidence.

5. **Verify Dolby Vision** keeps the declared Dolby Vision profile, color and
   original stream indexes in the initial catalog, but verifies full RPU
   coverage, CRC and syntax in a separate task. It performs the same two
   read-only passes as the complete probe, so this moves I/O off the scan's
   critical path rather than reducing total reads. The task uses the shared
   background analysis slot and yields between streams. Its defaults include a
   successful scan signal, startup recovery, and a check every 15 minutes,
   with a 20-minute automatic run limit. Temporary verification failures back
   off for 15 and 30 minutes; a third failure needs a deliberate retry.
   A warm scan of an unchanged source does not reset its retry budget.

Dolby Vision verification is private, tied to the indexed source revision,
stream, verification version, and installed FFmpeg. Keep FFmpeg and its runtime
libraries unchanged while Goby is running. After a replacement and restart, a
successful fast rescan can enqueue new checks for previously settled sources.
Original playback and client-supported direct play need no result. New
conversion and background clip plans use applicable proof only after authorizing
the source; a request does not run the verifier. Unproved Dolby Vision is not
treated as ordinary HDR or SDR, and an existing HLS plan is not replaced. The
administrator's media details show verification status per
stream. `verified` means both physical checks completed, not that every
conversion is supported. `pending` or `retrying` is not proof; an unfinished
scan may need a successful rescan before this work can run. `unsupported`,
`failed`, and `unknown` do not authorize conversion.

The other fast-ingest tasks have hourly default retry opportunities.
Administrator cancellation of an ingest task suppresses automatic retry of the
affected scan generations; a fresh successful scan or a manual start can retry
them. An interrupted or cancelled scan cannot authorize its queued work.
Removing the fast-ingest setting stops new deferred work. Pending local imports
can still finish, and a synchronous rescan can reauthorize them without bypassing
the final source proof. The import itself never writes sidecars. It can request
[automatic NFO regeneration](local-metadata.md#automatic-regeneration-of-damaged-sidecars)
for confirmed damage, independently of fast ingest. That task needs its own
write opt-in.

## Automatic seek-index publication retries

If the final source proof cannot immediately acquire read capacity, the
publication transaction rolls back without waiting while holding database locks.
After the worker and its source grant retire, the same automatic task child
can be claimed again. Each child has up to three publication retries, with
backoffs of 0.5, 1, and 2 seconds before dispatch. Playback yields do not spend
this budget.

Each retry obtains a new execution token, rechecks the completed scan and source,
and skips indexes already committed. If the short retry budget runs out, the
child reports `seek_publish_busy`; uncommitted rows remain pending for a later
scheduled or manual run. This does not change manual task execution, the separate
cooldown for an analyzer that produces no usable index, or the handling of
source changes, cancellation, or uncertain rollback or reader retirement.

## Bounded seek-index yielding

When fast library ingest is enabled with transcoding and FFmpeg configured,
automatic seek-index reads yield briefly to eligible foreground playback starts.
It delays only new **automatic** seek-index reads. It changes neither catalog
and NFO publication nor the behavior of direct play, explicit task runs, or
**Refresh media details**. An analyzer that has already started is not
interrupted.

- Give the first completed scan of a source revision a 1.5-second grace
  period. After that, only a verified user playback preparing a zero-position
  legacy MPEG-TS HLS video-copy stream can make a new index read in the same
  configured storage domain yield. A domain is the configured storage anchor,
  not the item, library, or inferred physical NAS. Probes and passive playlist
  refreshes do not renew protection.
- A playback hint expires no later than three seconds after the playback was
  prepared. Serving the first segment with a body, retiring the playback, or
  revoking the user's access releases the hint sooner. This is a scheduling
  hint, not a read reservation or an authorization decision.
- A yielded task releases its worker and source grant. It may retry the same
  child after its persisted deadline with a new executor token and fresh source
  checks. A same-source rescan cannot reset the original queue age. After 30
  seconds from queueing that source revision and index version, this policy no
  longer delays it, even with repeated starts. Other scheduler and storage
  limits and the normal failed-index retry policy still apply.
