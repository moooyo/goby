import assert from 'node:assert/strict';
import test from 'node:test';
import { analysisIntroStatus, analysisDraft, analysisRevision, parseAnalysisDraft, supportsVideoAnalysis, validAnalysisConfiguration, validAnalysisDetection, validAnalysisItems, validAnalysisOverview, validAnalysisProfile } from './mediaAnalysis.ts';
import type { AnalysisDetection, AnalysisItem, AnalysisProfile, IntroSkipperCandidate } from './mediaAnalysis.ts';
import { design3MediaMessages } from './feature-i18n-design3-media.ts';

const profile: AnalysisProfile = { AutoPublishIntros: true, PreviewIntervalSeconds: 10, PreviewQuality: 80, MaxSourceBytes: 128 * 2 ** 30, MaxItemRuntimeSeconds: 1200, FeatureCacheMaxBytes: 128 * 2 ** 20,
  IntroSkipper: { AnalysisPercent: 25, AnalysisLengthLimit: 10, MinimumIntroDuration: 15, MaximumIntroDuration: 120, MaximumFingerprintPointDifferences: 6, MaximumTimeSkip: 3.5, InvertedIndexShift: 2 } };
const stamp = '2026-09-21T00:00:00Z';
function detection(): AnalysisDetection {
  return { ItemId: 'episode-1', Revision: '9007199254740993', ManualRevision: '9007199254740994', SourceRevision: 'source-current', Status: 'not_analyzed', Reasons: ['not_analyzed'], IntroSkipperCandidate: null, Effective: null, Suppressed: false, UpdatedAt: '0001-01-01T00:00:00Z' };
}
function item(): AnalysisItem { return { Id: 'episode-1', Name: 'Pilot', Type: 'Episode', LibraryId: 'library-1', MediaSourceId: 'media-source-1', SourceRevision: 'source-current', Detection: detection(), Previews: [] }; }

test('video analysis accepts the supported catalog types but not music or collections', () => {
  for (const type of ['movies', 'tvshows', 'mixed']) assert.equal(supportsVideoAnalysis(type), true, type);
  for (const type of ['music', 'boxsets', '']) assert.equal(supportsVideoAnalysis(type), false, type);
});

test('Chinese credits labels distinguish a library from a single title', () => {
  assert.equal(design3MediaMessages['Credits markers'], '片尾标记');
  assert.equal(design3MediaMessages['Detect credits in this library'], '检测此媒体库的片尾');
  assert.equal(design3MediaMessages['Detect credits in this library again'], '重新检测此媒体库的片尾');
  assert.equal(design3MediaMessages['Detect credits'], '识别此影片片尾');
  assert.equal(design3MediaMessages['Detect credits again'], '重新识别此影片片尾');
});

test('processing edits keep exact values and retain automatic publication', () => {
  const value = { ...profile, AutoPublishIntros: false, MaxSourceBytes: 1, PreviewQuality: 95, FeatureCacheMaxBytes: 512 * 2 ** 20 };
  const draft = analysisDraft(value);
  assert.equal('AutoPublishIntros' in draft, false);
  assert.deepEqual(parseAnalysisDraft(draft), { errors: {}, profile: { ...value, AutoPublishIntros: true } });
  draft.MaxSourceBytes = '4096';
  assert.equal(value.MaxSourceBytes, 1);
  assert.equal(parseAnalysisDraft(draft).profile?.MaxSourceBytes, 4096);
});

test('credits capability fields preserve older overviews and reject malformed explicit capability data', () => {
  const configuration = { Revision: '1', Profile: profile, Defaults: profile, UpdatedAt: stamp };
  const runtime = { Configured: true, IntroAvailable: true, PreviewAvailable: true, Reasons: [], Cache: null };
  assert.equal(validAnalysisOverview({ Configuration: configuration, Runtime: runtime }), true);
  assert.equal(validAnalysisOverview({ Configuration: configuration, Runtime: { ...runtime, CreditsAvailable: false, CreditsReasons: ['missing_tool'] } }), true);
  assert.equal(validAnalysisOverview({ Configuration: configuration, Runtime: { ...runtime, CreditsAvailable: 'true' } }), false);
  assert.equal(validAnalysisOverview({ Configuration: configuration, Runtime: { ...runtime, CreditsAvailable: true, CreditsReasons: null } }), false);
});

test('subtitle timeline capabilities accept older overviews and reject malformed explicit values', () => {
  const configuration = { Revision: '1', Profile: profile, Defaults: profile, UpdatedAt: stamp };
  const runtime = { Configured: true, IntroAvailable: true, PreviewAvailable: true, Reasons: [], Cache: null };
  assert.equal(validAnalysisOverview({ Configuration: configuration, Runtime: runtime }), true);
  assert.equal(validAnalysisOverview({ Configuration: configuration, Runtime: { ...runtime, SubtitleTimelineAvailable: false, SubtitleTimelineReasons: ['missing_tool'] } }), true);
  assert.equal(validAnalysisOverview({ Configuration: configuration, Runtime: { ...runtime, SubtitleTimelineAvailable: 'true' } }), false);
  assert.equal(validAnalysisOverview({ Configuration: configuration, Runtime: { ...runtime, SubtitleTimelineAvailable: true, SubtitleTimelineReasons: null } }), false);
});

test('processing bounds reject empty, fractional, exponential and out-of-range edits atomically', () => {
  for (const [key, values] of Object.entries({ PreviewIntervalSeconds: ['', '0', '1', '121', '2e1', '10.0'], PreviewQuality: ['39', '96'], MaxSourceBytes: ['0', String(2 ** 40 + 1)], MaxItemRuntimeSeconds: ['0', '7201'], FeatureCacheMaxBytes: [String(2 ** 20 - 1), String(512 * 2 ** 20 + 1)] })) {
    for (const value of values) {
      const result = parseAnalysisDraft({ ...analysisDraft(profile), [key]: value });
      assert.equal(result.profile, undefined, `${key}=${value}`);
      assert.ok(result.errors[key as keyof typeof result.errors]);
    }
  }
  assert.equal(validAnalysisProfile({ ...profile, AutoPublishIntros: null }), false);
  assert.equal(validAnalysisProfile({ ...profile, PreviewQuality: '80' }), false);
});

test('Intro Skipper fields retain decimal gaps and never mutate the saved profile', () => {
  const draft = analysisDraft(profile);
  assert.equal(draft.IntroSkipper.MaximumTimeSkip, '3.5');
  draft.IntroSkipper.MaximumTimeSkip = '3.75';
  draft.IntroSkipper.MaximumFingerprintPointDifferences = '0';
  draft.IntroSkipper.InvertedIndexShift = '32';
  const parsed = parseAnalysisDraft(draft);
  assert.deepEqual(parsed.errors, {});
  assert.deepEqual(parsed.profile?.IntroSkipper, { ...profile.IntroSkipper, MaximumTimeSkip: 3.75, MaximumFingerprintPointDifferences: 0, InvertedIndexShift: 32 });
  assert.equal(profile.IntroSkipper.MaximumTimeSkip, 3.5);
  assert.equal(validAnalysisProfile(parsed.profile), true);
});

test('Intro Skipper rejects incomplete contracts and unsupported numeric values', () => {
  assert.equal(validAnalysisProfile({ ...profile, IntroSkipper: undefined }), false);
  for (const key of Object.keys(profile.IntroSkipper)) {
    assert.equal(validAnalysisProfile({ ...profile, IntroSkipper: { ...profile.IntroSkipper, [key]: undefined } }), false, key);
  }
  for (const [key, values] of Object.entries({ AnalysisPercent: ['', '0', '51', '2.5', '2e1'], AnalysisLengthLimit: ['0', '11'], MinimumIntroDuration: ['0', '601'], MaximumIntroDuration: ['0', '601'], MaximumFingerprintPointDifferences: ['-1', '33'], MaximumTimeSkip: ['', '-1', '30.01', 'NaN', 'Infinity', '3e0', '3,5'], InvertedIndexShift: ['-1', '33'] })) {
    for (const value of values) {
      const result = parseAnalysisDraft({ ...analysisDraft(profile), IntroSkipper: { ...analysisDraft(profile).IntroSkipper, [key]: value } });
      assert.equal(result.profile, undefined, `${key}=${value}`);
      assert.ok(result.errors[`IntroSkipper.${key}` as keyof typeof result.errors]);
    }
  }
  for (const value of [NaN, Infinity, -Infinity, '3.5', -1, 30.1]) assert.equal(validAnalysisProfile({ ...profile, IntroSkipper: { ...profile.IntroSkipper, MaximumTimeSkip: value } }), false);
});

test('Intro Skipper minimum and maximum duration errors identify both fields', () => {
  const draft = analysisDraft(profile);
  draft.IntroSkipper.MinimumIntroDuration = '121';
  const invalid = parseAnalysisDraft(draft);
  assert.equal(invalid.profile, undefined);
  assert.ok(invalid.errors['IntroSkipper.MinimumIntroDuration']);
  assert.ok(invalid.errors['IntroSkipper.MaximumIntroDuration']);
  assert.equal(validAnalysisProfile({ ...profile, IntroSkipper: { ...profile.IntroSkipper, MinimumIntroDuration: 121 } }), false);
  draft.IntroSkipper.MaximumIntroDuration = '121';
  assert.deepEqual(parseAnalysisDraft(draft).errors, {});
});

test('configuration and decision revisions remain exact decimal strings across the safe-number boundary', () => {
  assert.equal(analysisRevision('9007199254740993'), true);
  assert.equal(analysisRevision('9223372036854775807'), true);
  assert.equal(analysisRevision('9223372036854775808'), false);
  assert.equal(analysisRevision('01'), false);
  assert.equal(analysisRevision(9007199254740993), false);
  assert.equal(analysisRevision('0'), false);
  assert.equal(analysisRevision('0', true), true);
  assert.equal(validAnalysisConfiguration({ Revision: '9007199254740993', Profile: profile, Defaults: profile, UpdatedAt: stamp }), true);
  assert.equal(validAnalysisDetection(detection()), true);
  assert.equal(validAnalysisDetection({ ...detection(), ManualRevision: undefined }), false);
  assert.equal(validAnalysisDetection({ ...detection(), ManualRevision: 2 }), false);
});

test('unavailable runtime and absent detection are data, but malformed accounting and mixed item identities are rejected', () => {
  const configuration = { Revision: '1', Profile: profile, Defaults: profile, UpdatedAt: stamp };
  assert.equal(validAnalysisOverview({ Configuration: configuration, Runtime: { Configured: false, IntroAvailable: false, PreviewAvailable: false, Reasons: ['missing_ffmpeg'], Cache: null } }), true);
  assert.equal(validAnalysisOverview({ Configuration: configuration, Runtime: { Configured: false, IntroAvailable: false, PreviewAvailable: false, Reasons: [], Cache: {} } }), false);
  assert.equal(validAnalysisItems({ Items: [item()], TotalRecordCount: 1, StartIndex: 0, Limit: 25 }, 0, 25), true);
  assert.equal(validAnalysisItems({ Items: [item(), item()], TotalRecordCount: 2, StartIndex: 0, Limit: 25 }, 0, 25), false);
  assert.equal(validAnalysisItems({ Items: [{ ...item(), Detection: { ...detection(), ItemId: 'another-item' } }], TotalRecordCount: 1, StartIndex: 0, Limit: 25 }, 0, 25), false);
  assert.equal(validAnalysisItems({ Items: [item()], TotalRecordCount: 1, StartIndex: 25, Limit: 25 }, 0, 25), false);
});

test('unreliable candidates never appear as an available playback intro', () => {
  const value = item();
  value.Detection.Status = 'review';
  assert.equal(analysisIntroStatus(value), 'No intro detected');
  assert.equal(analysisIntroStatus({ ...value, Detection: { ...value.Detection, Status: 'qualified' } }), 'No intro detected');
  value.Detection.Effective = { StartTicks: 0, EndTicks: 100_000_000, Provenance: 'Detected' };
  assert.equal(analysisIntroStatus(value), 'Intro available');
  assert.equal(analysisIntroStatus(item()), 'Not analyzed');
  assert.equal(analysisIntroStatus({ ...item(), Type: 'Movie' }), 'Not applicable');
  assert.equal(analysisIntroStatus({ ...item(), Detection: { ...detection(), Status: 'stale' } }), 'Needs analysis');
  assert.equal(analysisIntroStatus({ ...item(), Detection: { ...detection(), Status: 'failed' } }), 'Analysis failed');
});

test('Intro Skipper candidates use their actual audio pair without visual evidence or implied publication', () => {
  const candidate: IntroSkipperCandidate = { Interval: { StartTicks: 20_000_000, EndTicks: 200_000_000 }, UpstreamCommit: '6e0cb179007ac4c16cd9f358e9a617e791e9bf06',
    Support: [1, 2].map((index) => ({ EpisodeKey: `episode-${index}`, SourceKey: `source-${index}`, ContentIdentity: `content-${index}`, AlgorithmProfile: 'intro-skipper-audio', Interval: { StartTicks: 20_000_000, EndTicks: 200_000_000 } })) };
  const current = { ...detection(), Status: 'qualified', IntroSkipperCandidate: candidate };
  assert.equal(validAnalysisDetection(current), true);
  assert.equal(analysisIntroStatus({ ...item(), Detection: current }), 'No intro detected');
  assert.equal(analysisIntroStatus({ ...item(), Detection: { ...current, Effective: { ...candidate.Interval, Provenance: 'Detected' } } }), 'Intro available');
  assert.equal(validAnalysisDetection({ ...current, IntroSkipperCandidate: { ...candidate, Support: [] } }), false);
  assert.equal(validAnalysisDetection({ ...current, IntroSkipperCandidate: { ...candidate, Support: [candidate.Support[0], candidate.Support[0]] } }), false);
  assert.equal(validAnalysisDetection({ ...current, IntroSkipperCandidate: { ...candidate, UpstreamCommit: '' } }), false);
  assert.equal(validAnalysisDetection({ ...current, IntroSkipperCandidate: { ...candidate, Support: candidate.Support.map((support) => ({ ...support, AlgorithmProfile: '' })) } }), false);
  assert.equal(validAnalysisDetection({ ...detection(), IntroSkipperCandidate: undefined }), false);
  assert.equal(validAnalysisDetection({ ...detection(), Status: 'stale', Reasons: ['algorithm_changed'] }), true);
});
