import assert from 'node:assert/strict';
import test from 'node:test';
import {
  ADMIN_SECTIONS,
  DEFAULT_ADMIN_SECTION,
  formatAdminHash,
  isAdminSection,
  parseAdminHash,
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
