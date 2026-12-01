import {drawSliceBoard, sliceMetricRoles} from './slice-trace-board.mjs';

/** Apply these display-only changes while exporting the recorded canary suite.
 * The standalone renderer checkout stays untouched. Its original and adapted
 * source hashes are retained in every drawing's provenance.
 */
export function canaryRenderer(source) {
  const replace = (before, after) => {
    if (source.split(before).length !== 2) throw new Error('Canary renderer adapter needs review: source changed.');
    source = source.replace(before, after);
  };
  replace("const revisionCaption = indexed.revisions.length > 1 ? ` · ${indexed.revisions.join(' → ')}` : '';",
    "const activeRevisions = indexed.revisions.filter(name => !name.startsWith('cleanup '));\n  const revisionCaption = activeRevisions.length > 1 ? ` · ${activeRevisions.join(' → ')}` : '';");
  const row = 'const row = observed.get(JSON.stringify([revisionName, role]));';
  replace(row, row + "\n    if (revisionName.startsWith('cleanup ') && !row?.revision.pods.length && !row?.revision.requested && !row?.revision.ready) continue;");
  replace('Recorded API observations · time compressed', 'All API observations retained · clock shows presentation time');
  replace('function drawBoard(ctx: CanvasRenderingContext2D, input: RenderInput, box: BoardLayout, hits: HitRegion[]): void {',
    'function drawBoard(ctx: CanvasRenderingContext2D, input: RenderInput, box: BoardLayout, hits: HitRegion[]): void {\n' +
    '  if (input.scenario.id.startsWith("canary-slices") && !input.moment.frame?.roles.some(role => !/^Slice \\d+\\//.test(role.name))) return drawSliceBoard(ctx, input, box, hits, {indexScenario, text, line, tile, revisionSwatch, hit});');
  replace("return name.replaceAll('<unassigned>', 'unassigned');",
    "return name.replaceAll('<unassigned>', 'unassigned').replace(/^(Slice \\d+\\/)model\\//, '$1');");
  replace("const side = layout === 'right', names = indexScenario(scenario).roles;",
    "const side = layout === 'right', allNames = indexScenario(scenario).roles;\n" +
    "  const names = scenario.id.startsWith('canary-slices') && !moment.frame?.roles.some(role => !/^Slice \\d+\\//.test(role.name)) ? sliceMetricRoles(allNames) : allNames;");
  return source + `\nconst drawSliceBoard = ${drawSliceBoard.toString()};\nconst sliceMetricRoles = ${sliceMetricRoles.toString()};\n`;
}
