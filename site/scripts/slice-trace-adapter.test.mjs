import assert from 'node:assert/strict';
import test from 'node:test';
import {sliceObservedState, sliceObserverBounds} from './slice-trace-adapter.mjs';
import {drawSliceBoard, sliceMetricRoles} from './slice-trace-board.mjs';

test('slice normalizer keeps per-slice resources and budgets together without changing raw data', () => {
  const label = 'disaggregatedset.x-k8s.io/slice';
  const parent = 'leaderworkerset.sigs.k8s.io/name';
  const state = {ds: {spec: {slices: 2}}, lws: [0, 1].map(i => ({metadata: {name: `w${i}`, labels: {[label]: String(i)}}})),
    pods: [0, 1].map(i => ({metadata: {name: `p${i}`, labels: {[parent]: `w${i}`}}}))};
  const before = structuredClone(state);
  const row = {slices: [0, 1].map(i => ({slice: i, bounds: [{role: 'model/prefill', availabilityFloor: i + 1}]}))};
  const bounds = sliceObserverBounds(row, input => input.slices[0].bounds);
  const result = sliceObservedState(state, new Map(), new Map(), bounds, (view, _a, _d, selected) => {
    const index = Number(view.lws[0].metadata.name.slice(1));
    assert.equal(view.lws.length, 1);
    assert.equal(view.pods.length, 1);
    assert.equal(view.pods[0].metadata.name, `p${index}`);
    assert.equal(view.ds.spec.slices, 1);
    return selected.map(b => ({name: b.role, floor: b.availabilityFloor}));
  });
  assert.deepEqual(result, [{name: 'Slice 0/model/prefill', floor: 1}, {name: 'Slice 1/model/prefill', floor: 2}]);
  assert.deepEqual(state, before);
  assert.throws(() => sliceObserverBounds({slices: [row.slices[0], row.slices[0]]}, input => input.slices[0].bounds), /unique/);
});

test('missing slice previews remain unknown, never borrowed from another slice', () => {
  const state = {ds: {spec: {slices: 2}}, lws: [], pods: []};
  const result = sliceObservedState(state, new Map(), new Map(), [{role: 'Slice 0/prefill', availabilityFloor: 7}],
    (_view, _a, _d, bounds) => [{name: 'prefill', floor: bounds[0]?.availabilityFloor ?? null}]);
  assert.deepEqual(result.map(r => r.floor), [7, null]);
});

test('slice board preserves every observed Pod, including temporarily unassigned virtual groups', () => {
  const names = ['Slice 0/model/prefill', 'Slice 0/model/decode', 'Slice 0/model'];
  const roles = names.map((name, i) => ({name, revisions: [{name: 'A', ready: 1, requested: 1, pods: [{id: `p${i}`, status: 'ready'}]}]}));
  const rendered = [];
  const noop = () => {};
  drawSliceBoard(null, {scenario: {}, moment: {frame: {roles}}, theme: {}}, {diagram: {x: 40, y: 232, width: 1840, height: 292}}, [], {
    indexScenario: () => ({roles: names, revisions: ['A']}), text: noop, line: noop,
    tile: (_ctx, _position, pod) => rendered.push(pod.id), revisionSwatch: () => ({}), hit: noop,
  });
  assert.deepEqual(rendered, ['p0', 'p1', 'p2']);
  assert.deepEqual(sliceMetricRoles([...names, 'prefill', 'decode']), names.slice(0, 2));
});
