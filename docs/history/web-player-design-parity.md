# Web Player design parity review

The reference for this review is the accepted implementation at `ad91df39`, including its `web/player/DESIGN-REVIEW.md` and design acceptance tests. The original `Goby-Player-A-v3.dc.html` and its runtime were supplied through an external design directory and are not in Git. This is a comparison with the accepted implementation, not a pixel match against the original handoff files.

| Surface | Restored or retained | Remaining differences |
| --- | --- | --- |
| Sign-in and navigation | Chinese sign-in, centered glass navigation, white active state, amber profile avatar, bottom navigation and transparent search/profile container on narrow screens. | Libraries are dynamic and the current application also has a Collections entry. Long library labels can be truncated visually. |
| Home | Full-bleed featured stage, thumbnail selection, dots with a shared active state, section rail, Continue Watching, and recent additions. | The original wheel/swipe deck, background color extraction, and motion are not reproduced. The native home feed lacks some old showcase metadata. Next Up and library shortcuts are retained. |
| Film and series libraries | Poster grid, soft backdrop, filter chips, automatic cursor pagination, character index, and hover/focus preview. | Browsing is per library. A–Z uses the server sort title rather than pinyin. The native catalog does not reproduce the original cross-library type counts or precomputed letter availability. |
| Favorites | Heart empty state, signed artwork and poster preview. | Results are grouped by library, not by the original All/Film/Series segments; the per-library browse view exposes the rest of each result set. |
| Search | Search field, type filters, query-aware empty state, and poster preview on results. | Recent-query and genre suggestions are not restored. Native search returns media records, not the original mixed people/genre suggestions. |
| Collections and playlists | Current native management remains accessible in the catalog visual language. | No separate collections page was part of the accepted reference. |
| Detail, episodes, and media | Full-bleed overview, explicit central play action, version selector, horizontal episodes, credits, and native media specs. | Episode hover does not drive the backdrop independently from the resume target. The original recommendations and media timeline with thumbnails, waveform, and subtitle ranges are not reproduced. |
| Profile and settings | Amber avatar, grouped preferences, subtitle preview, and account and device actions. | Historical watch activity/statistics, background theme options, and dedicated external-player settings are not restored. |
| Playback | Full-bleed picture, amber timeline, compact controls, and episode and subtitle behavior. The new danmaku panel uses the player’s dark glass, warm accents, and compact Chinese controls. | Danmaku was not in the original handoff. Current playback engines and capabilities are retained, and imagery does not set a series-specific player accent. |

The poster preview uses available native artwork and metadata. No legacy Emby requests, trailer discovery, or fabricated artwork are needed for the restored interaction. The danmaku redesign does not change provider consent, rendering, local preferences, or keyword matching.
