/** A compact observed-Pod board for eight slices. Both roles stay on the same
 * row; individual budgets remain in the existing metrics panel below it.
 * The exporter injects this function into the standalone Canvas renderer.
 */
export function sliceMetricRoles(names) {
  // Unassigned physical Pods stay visible on the board. They do not have a
  // separate logical-role budget; avoid empty columns for those placeholders.
  return names.filter(name => /^Slice \d+\/(?:model\/)?(?:prefill|decode)$/.test(name));
}

export function drawSliceBoard(ctx, input, box, hits, helpers) {
  const {indexScenario, text, line, tile, revisionSwatch, hit} = helpers;
  const {scenario, moment, theme} = input;
  const indexed = indexScenario(scenario);
  const indices = [...new Set(indexed.roles.flatMap(name => {
    const match = /^Slice (\d+)\//.exec(name);
    return match ? [Number(match[1])] : [];
  }))].sort((a, b) => a - b);
  text(ctx, 'Slice', box.diagram.x, 205, theme, {size: 20, bold: true});
  const other = indexed.roles.some(name => /^Slice \d+\//.test(name) && !['prefill', 'decode'].includes(name.split('/').at(-1)));
  const lanes = other ? [{name: 'prefill', x: 185, end: 685}, {name: 'decode', x: 775, end: 1275}, {name: 'other', x: 1365, end: 1860}]
    : [{name: 'prefill', x: 215, end: 945}, {name: 'decode', x: 1040, end: 1855}];
  for (const lane of lanes) {
    text(ctx, lane.name === 'other' ? 'Unassigned / other Pods' : lane.name === 'prefill' ? 'Prefill · Pods' : 'Decode · Pods', lane.x, 205, theme, {size: 20, bold: true});
    text(ctx, 'Ready / requested', lane.end, 205, theme, {size: other ? 16 : 18, align: 'right'});
  }
  if (!moment.frame) {
    text(ctx, 'No API observation yet.', box.diagram.x + 20, box.diagram.y + 40, theme, {size: 26});
    return;
  }
  const height = box.diagram.height / Math.max(1, indices.length);
  for (const [row, index] of indices.entries()) {
    const y = box.diagram.y + height * (row + .5);
    text(ctx, `Slice ${index}`, box.diagram.x + 8, y, theme, {size: 21, bold: true});
    line(ctx, box.diagram.x, y + height / 2, box.diagram.x + box.diagram.width, y + height / 2, theme.border, .6);
    for (const lane of lanes) {
      const roles = moment.frame.roles.filter(r => r.name.startsWith(`Slice ${index}/`) && (lane.name === 'other'
        ? !['prefill', 'decode'].includes(r.name.split('/').at(-1)) : r.name.split('/').at(-1) === lane.name));
      const revisions = roles.flatMap(role => role.revisions.map(revision => ({...revision, role: role.name})));
      const sum = key => !roles.length || revisions.some(r => r[key] == null) ? '?' : String(revisions.reduce((n, r) => n + r[key], 0));
      text(ctx, roles.length ? `${sum('ready')} / ${sum('requested')}` : '—', lane.end - 20, y, theme, {size: 21, align: 'right'});
      let column = 0;
      for (const revision of revisions) {
        if (!revision.pods.length) continue;
        const swatch = revisionSwatch(theme, Math.max(0, indexed.revisions.indexOf(revision.name)));
        text(ctx, revision.name, lane.x + column, y, theme, {size: 18, color: swatch.text, bold: true});
        column += 34;
        for (const pod of revision.pods) {
          const size = Math.min(27, height * .73);
          const position = {x: lane.x + column, y: y - size / 2, width: size, height: size};
          tile(ctx, position, pod, swatch, theme);
          hit(hits, position, `${revision.role} · ${revision.name} · Pod ${pod.display_label ?? pod.id}`,
            `Status: ${pod.status}; complete group Ready: ${pod.group_ready}.\nPod ID: ${pod.id}\nGroup ID: ${pod.group}`);
          column += size + 10;
        }
        column += 22;
      }
    }
  }
}
