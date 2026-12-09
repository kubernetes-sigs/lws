import assert from 'node:assert/strict';
import test from 'node:test';
import {canaryRenderer} from './canary-renderer.mjs';

// Keep the external renderer's patch points explicit without requiring a
// separate checkout to test the export adapter.
const snippets = [
  ["const revisionCaption = indexed.revisions.length > 1 ? ` · ${indexed.revisions.join(' → ')}` : '';",
    "const activeRevisions = indexed.revisions.filter(name => !name.startsWith('cleanup '));\n  const revisionCaption = activeRevisions.length > 1 ? ` · ${activeRevisions.join(' → ')}` : '';"],
  ['const row = observed.get(JSON.stringify([revisionName, role]));',
    "if (revisionName.startsWith('cleanup ') && !row?.revision.pods.length && !row?.revision.requested && !row?.revision.ready) continue;"],
  ['Recorded API observations · time compressed',
    'All API observations retained · clock shows presentation time'],
  ['function drawBoard(ctx: CanvasRenderingContext2D, input: RenderInput, box: BoardLayout, hits: HitRegion[]): void {',
    'if (input.scenario.id.startsWith("canary-slices") && !input.moment.frame?.roles.some(role => !/^Slice \\d+\\//.test(role.name))) return drawSliceBoard(ctx, input, box, hits, {indexScenario, text, line, tile, revisionSwatch, hit});'],
  ["return name.replaceAll('<unassigned>', 'unassigned');",
    "return name.replaceAll('<unassigned>', 'unassigned').replace(/^(Slice \\d+\\/)model\\//, '$1');"],
  ["const side = layout === 'right', names = indexScenario(scenario).roles;",
    "const side = layout === 'right', allNames = indexScenario(scenario).roles;\n  const names = scenario.id.startsWith('canary-slices') && !moment.frame?.roles.some(role => !/^Slice \\d+\\//.test(role.name)) ? sliceMetricRoles(allNames) : allNames;"],
];
const source = snippets.map(([before]) => before).join('\n');

test('canary renderer applies every display patch and injects standalone helpers', () => {
  const adapted = canaryRenderer(source + '\n// unrelated renderer code');
  for (const [, expected] of snippets) assert.ok(adapted.includes(expected), expected);
  assert.ok(adapted.includes('// unrelated renderer code\n'));
  const helpers = new Function(adapted.slice(adapted.indexOf('\nconst drawSliceBoard =')) +
    '\nreturn {drawSliceBoard, sliceMetricRoles};')();
  assert.equal(typeof helpers.drawSliceBoard, 'function');
  assert.deepEqual(helpers.sliceMetricRoles(['Slice 0/prefill', 'Slice 1/model/decode', 'Slice 1/model/<unassigned>']),
    ['Slice 0/prefill', 'Slice 1/model/decode']);
});

test('canary renderer rejects missing or duplicated patch points', () => {
  for (const [before] of snippets) {
    for (const replacement of ['', `${before}\n${before}`]) {
      assert.throws(() => canaryRenderer(source.replace(before, replacement)),
        /Canary renderer adapter needs review: source changed\./, before);
    }
  }
});
