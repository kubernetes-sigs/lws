import assert from 'node:assert/strict';
import test from 'node:test';
import {createHash} from 'node:crypto';
import {readFile} from 'node:fs/promises';
import {gunzipSync} from 'node:zlib';
import {buildRoleChangeTimeline} from './role-change-presentation.mjs';
import {parseDrawing} from '../assets/js/animation-player.ts';

function scenario() {
  const aggregate = {name: 'aggregate', desired: 8, revisions: []};
  return {id: 'role-split--Ordinal--Deferred', frames: [
    {elapsed: 0, roles: [aggregate]},
    {elapsed: 1, roles: [{...aggregate, desired: null}, {name: 'prefill', desired: 3, revisions: []}, {name: 'decode', desired: 5, revisions: []}]},
  ], steps: [{id: 'create', title: 'Start with the original role set.', frame_indices: [0]},
    {id: 'split', title: 'Replace one aggregate role with Prefill and Decode.', frame_indices: [1]}], outcome: {passed: true}};
}

test('changing requested roles retains the old role observations and all frames', () => {
  const input = scenario(), copy = structuredClone(input), timeline = buildRoleChangeTimeline(input);
  const observed = timeline.moments.filter(m => !m.noNewObservation);
  assert.deepEqual(observed.map(m => m.frameIndex), [0, 1]);
  assert.match(observed[0].card.lines[0], /aggregate/);
  assert.match(observed[1].card.lines[0], /prefill=3 \+ decode=5/);
  assert.doesNotMatch(observed[1].card.lines[0], /aggregate/);
  assert.equal(observed[1].frame.roles[0].name, 'aggregate', 'Removed roles remain in the observed board');
  assert.equal(observed[1].frame.roles[0].desired, null, 'Unknown/removed targets must not become invented zeroes');
  assert.deepEqual(input, copy);
});

test('missing/duplicate observations cannot be silently omitted or replayed twice', () => {
  const missing = scenario(); missing.steps[1].frame_indices = [];
  assert.throws(() => buildRoleChangeTimeline(missing), /Missing API observations/);
  const duplicate = scenario(); duplicate.steps[1].frame_indices = [0, 1];
  assert.throws(() => buildRoleChangeTimeline(duplicate), /once, in order/);
});

test('failed checks and reads remain explicit even when passing prose is shortened', () => {
  const input = scenario();
  input.read_errors_at = [.5, 2];
  input.steps[1].checks = {passed: false, lines: ['Old aggregate capacity was lost.']};
  input.outcome = {passed: false, detail: 'Failed', error: 'The held role was still loading.'};
  const moments = buildRoleChangeTimeline(input).moments;
  assert.ok(moments.some(m => m.card.kind === 'check' && m.card.verdict === false));
  assert.match(moments.flatMap(m => m.card.lines).join('\n'), /API read failed/);
  assert.match(moments.at(-1).card.lines.join('\n'), /failed API read.*after/);
  assert.equal(moments.at(-1).card.verdict, false);
});

test('bundled role transitions cover both identities and retain complete observed outcomes', async () => {
  const catalog = JSON.parse(await readFile(new URL('../data/trace_player.json', import.meta.url)));
  const group = catalog.find(g => g.id === 'role-changes');
  assert.equal(group.scenarios.length, 4);
  assert.deepEqual(new Set(group.scenarios.map(s => s.id)), new Set(['role-split', 'role-add'].flatMap(family =>
    ['Ordinal', 'Hash'].map(identity => `${family}--${identity}--Deferred`))));
  for (const entry of group.scenarios) {
    const bytes = await readFile(new URL(`../static${entry.source}`, import.meta.url));
    assert.equal(bytes.readUInt32LE(4), 0, 'Gzip timestamp is deterministic');
    const drawing = parseDrawing(JSON.parse(gunzipSync(bytes)));
    assert.equal(drawing.source.outcome.passed, true, entry.id);
    for (const [field, file] of [['presentationHash', 'role-change-presentation.mjs'], ['exporterHash', 'export-role-change-recordings.mjs']]) {
      const hash = createHash('sha256').update(await readFile(new URL(file, import.meta.url))).digest('hex');
      assert.equal(drawing.source[field], hash, `Regenerate ${entry.id} after changing ${file}`);
    }
    assert.match(drawing.provenance.controller_commit, /^[a-f0-9]{40}$/);
    const observed = drawing.frames.filter(f => !f.source.heldObservation).map(f => f.source.observation);
    assert.deepEqual(observed, Array.from({length: drawing.source.observations}, (_, i) => i), entry.id);
    const targets = drawing.source.finalRoles.filter(r => r.desired != null);
    assert.deepEqual(targets.map(r => r.name).sort(), entry.id.startsWith('role-split') ? ['decode', 'prefill'] : ['decode', 'encode', 'prefill']);
    for (const role of targets) {
      const b = role.revisions.find(r => r.name === 'B');
      const desired = entry.id.startsWith('role-split') ? {prefill: 3, decode: 5}[role.name] : 2;
      assert.equal(role.desired, desired);
      assert.equal(b.requested, desired); assert.equal(b.ready, desired);
    }
    for (const role of drawing.source.finalRoles) for (const rev of role.revisions) {
      if (rev.name !== 'B') assert.equal(rev.pods.length, 0, 'Final observation must have no old Pods');
    }
    const captions = drawing.frames.map(f => f.caption).join('\n');
    assert.match(captions, /Requested roles:/);
    if (entry.id.startsWith('role-split')) assert.match(captions, /Requested roles: aggregate=8\./);
    assert.match(drawing.primitives.filter(p => p.type === 'text').map(p => p.text).join('\n'), entry.id.startsWith('role-split') ? /aggregate/ : /encode/);
  }
});
