# Web danmaku handoff — 2026-12-18

## Delivered

The Web Player implementation is on `main` through `6539d76f`. It fetches danmaku directly in the browser through the approved provider after the viewer opts in. The player supports matching, timing offset, display area, speed, opacity, font size, density, independent scrolling/top/bottom filters, and case-insensitive keyword blocking. Display and filter preferences are local to the browser. The enable switch is not persisted, and keyword rules are not sent to the provider.

## Verification

The final implementation passed the production Web build, all 397 Web unit tests, and the Chromium danmaku regression on `test-env`. The browser regression verified filtering against synthetic playback, settings persistence, and unchanged provider request counts. An earlier real browser check from localhost returned 7,304 comments for the first episode of *Frieren: Beyond Journey's End*; it did not test a production origin. Temporary test services and files were removed. The closeout changes documentation only; tests were not rerun.

## Outstanding: production version only

The production URL and running image reference were not available. GitHub had no deployment record, and the repository's OCI CI job builds without publishing. `origin/main` containing the feature is not evidence that the production instance serves it. No production login, playback, deployment, or NAS access occurred.

When the production URL or the running image's revision is provided, compare it against `6539d76f`. For a read-only HTTP check, run the following against the provided URL and inspect the served Player bundle for `Top comments`, `Bottom comments`, and `Blocked keywords`. The bundle may be a lazy-loaded `PlayerPage-*.js` asset. These strings confirm that the feature is present, not the exact deployed Git revision; use the deployment's build metadata for the exact revision.

```bash
curl --fail --silent --show-error --location -- "$PROD_URL"
```

Stop after version or feature presence is confirmed. Do not log in, play media, modify production, or access NAS for this version-only check.
