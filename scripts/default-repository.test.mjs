import test from 'node:test';
import assert from 'node:assert/strict';
import {defaultRepository} from '../web/assets/search-model.mjs';

const repo = (name, extra = {}) => ({name, enabled: true, deleted: false, published_index_count: 1, observed_at: '2026-11-18T00:00:00Z', ...extra});

test('the first screen shows context4ai/sourcegraph whenever it is searchable', () => {
  const catalog = [repo('team/a', {observed_at: '2026-11-18T09:00:00Z'}), repo('context4ai/sourcegraph')];
  assert.equal(defaultRepository(catalog, 'team/a'), 'context4ai/sourcegraph');
  assert.equal(defaultRepository([repo('team/a'), repo('context4ai/sourcegraph', {enabled: false})], 'team/a'), 'team/a');
  assert.equal(defaultRepository([repo('team/a'), repo('context4ai/sourcegraph', {published_index_count: 0})], ''), 'team/a');
});
