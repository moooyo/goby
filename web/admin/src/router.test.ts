import assert from 'node:assert/strict';
import test from 'node:test';
import {
  ADMIN_SECTIONS,
  DEFAULT_ADMIN_SECTION,
  DIAGNOSTICS_CATEGORIES,
  formatAdminHash,
  isAdminSection,
  isDiagnosticsCategory,
  parseAdminHash,
  parseAdminRoute,
} from './router.ts';

test('parseAdminHash resolves every valid AdminSection across canonical and shorthand forms', () => {
  for (const section of ADMIN_SECTIONS) {
    assert.equal(parseAdminHash(`#/${section}`), section);
    assert.equal(parseAdminHash(`#${section}`), section);
    assert.equal(parseAdminHash(`#/${section}/`), section);
    assert.equal(parseAdminHash(`#/${section}?filter=active`), section);
    assert.equal(parseAdminHash(`#/${section.toUpperCase()}`), section);
    assert.equal(formatAdminHash(section), `#/${section}`);
    assert.equal(isAdminSection(section), true);
  }
});

test('parseAdminHash falls back to overview for empty or unknown hashes', () => {
  assert.equal(parseAdminHash(''), DEFAULT_ADMIN_SECTION);
  assert.equal(parseAdminHash('#'), DEFAULT_ADMIN_SECTION);
  assert.equal(parseAdminHash('#/'), DEFAULT_ADMIN_SECTION);
  assert.equal(parseAdminHash('#/unknown-section'), DEFAULT_ADMIN_SECTION);
  assert.equal(isAdminSection('unknown-section'), false);
});

test('parseAdminRoute and formatAdminHash support deep-linking #/metadata/<itemId>', () => {
  assert.deepEqual(parseAdminRoute('#/metadata/42'), { section: 'metadata', itemId: 42 });
  assert.deepEqual(parseAdminRoute('#metadata/42'), { section: 'metadata', itemId: 42 });
  assert.deepEqual(parseAdminRoute('#/metadata/42/'), { section: 'metadata', itemId: 42 });
  assert.deepEqual(parseAdminRoute('#/metadata/42?tab=locks'), { section: 'metadata', itemId: 42 });
  assert.deepEqual(parseAdminRoute('#/metadata'), { section: 'metadata' });
  assert.deepEqual(parseAdminRoute('#/metadata/0'), { section: 'metadata' });
  assert.deepEqual(parseAdminRoute('#/metadata/-5'), { section: 'metadata' });
  assert.deepEqual(parseAdminRoute('#/metadata/not-a-number'), { section: 'metadata' });
  assert.deepEqual(parseAdminRoute('#/libraries/42'), { section: 'libraries' });

  assert.equal(formatAdminHash('metadata', 42), '#/metadata/42');
  assert.equal(formatAdminHash('metadata', 0), '#/metadata');
  assert.equal(formatAdminHash('metadata', -1), '#/metadata');
  assert.equal(formatAdminHash('overview', 42), '#/overview');
});

test('parseAdminRoute resolves #/diagnostics, category query params, and shorthand aliases', () => {
  assert.deepEqual(parseAdminRoute('#/diagnostics'), { section: 'diagnostics' });
  assert.deepEqual(parseAdminRoute('#diagnostics'), { section: 'diagnostics' });
  assert.deepEqual(parseAdminRoute('#/health'), { section: 'diagnostics' });
  assert.deepEqual(parseAdminRoute('#health'), { section: 'diagnostics' });
  assert.deepEqual(parseAdminRoute('#/media-health'), { section: 'diagnostics' });
  assert.deepEqual(parseAdminRoute('#/MEDIA-HEALTH?category=duplicates'), {
    section: 'diagnostics',
    category: 'duplicates',
  });
  for (const category of DIAGNOSTICS_CATEGORIES) {
    assert.equal(isDiagnosticsCategory(category), true);
    assert.deepEqual(parseAdminRoute(`#/diagnostics?category=${category}`), {
      section: 'diagnostics',
      category,
    });
    assert.deepEqual(parseAdminRoute(`#/diagnostics?category=${category.toUpperCase()}&foo=1`), {
      section: 'diagnostics',
      category,
    });
    assert.equal(
      formatAdminHash('diagnostics', { category }),
      `#/diagnostics?category=${category}`,
    );
  }
  // Unknown or blank category is ignored cleanly.
  assert.deepEqual(parseAdminRoute('#/diagnostics?category=unknown_tab'), {
    section: 'diagnostics',
  });
  assert.deepEqual(parseAdminRoute('#/diagnostics?category='), {
    section: 'diagnostics',
  });
  assert.equal(isDiagnosticsCategory('unknown_tab'), false);

  assert.equal(parseAdminHash('#/health'), 'diagnostics');
  assert.equal(formatAdminHash('diagnostics'), '#/diagnostics');
  assert.equal(isAdminSection('diagnostics'), true);
  assert.equal(isAdminSection('health'), false);

  assert.deepEqual(parseAdminRoute('#/recovery'), { section: 'recovery' });
  assert.deepEqual(parseAdminRoute('#/backup'), { section: 'recovery' });
  assert.deepEqual(parseAdminRoute('#/restore'), { section: 'recovery' });
  assert.deepEqual(parseAdminRoute('#/backup-restore'), { section: 'recovery' });
  assert.equal(formatAdminHash('recovery'), '#/recovery');
  assert.equal(isAdminSection('recovery'), true);
  assert.equal(isAdminSection('backup'), false);
});
