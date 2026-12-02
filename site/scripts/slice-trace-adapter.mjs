/** Keep multi-slice observations and planner budgets separate during export.
 * Wrap the standalone normalizer's single-slice functions; never add counts or
 * invent a global budget from independently observed slice plans.
 */
const SLICE = 'disaggregatedset.x-k8s.io/slice';
const PARENT = 'leaderworkerset.sigs.k8s.io/name';
const prefix = index => `Slice ${index}/`;

export function sliceObserverBounds(row, singleSliceBounds) {
  if (row.error || !Array.isArray(row.slices) || row.slices.length <= 1) return singleSliceBounds(row);
  const seen = new Set();
  return row.slices.flatMap(slice => {
    if (!Number.isSafeInteger(slice.slice) || slice.slice < 0 || seen.has(slice.slice)) {
      throw new Error('A planner preview needs unique nonnegative slice indices');
    }
    seen.add(slice.slice);
    return singleSliceBounds({...row, slices: [slice]})
      .map(bound => ({...bound, role: prefix(slice.slice) + bound.role}));
  });
}

export function sliceObservedState(state, aliases, display, bounds = [], singleSliceState) {
  const count = state.ds?.spec?.slices ?? 1;
  if (count === 1) return singleSliceState(state, aliases, display, bounds);
  if (!Number.isSafeInteger(count) || count < 1 || count > 128) throw new Error('Invalid slice count for trace export');
  return Array.from({length: count}, (_, index) => {
    const lws = state.lws.filter(w => w.metadata.labels?.[SLICE] === String(index));
    const parents = new Set(lws.map(w => w.metadata.name));
    const pods = state.pods.filter(p => parents.has(p.metadata.labels?.[PARENT]) || p.metadata.labels?.[SLICE] === String(index));
    const name = prefix(index);
    const selected = bounds.filter(b => b.role.startsWith(name)).map(b => ({...b, role: b.role.slice(name.length)}));
    const view = {...state, ds: {...state.ds, spec: {...state.ds.spec, slices: 1}}, lws, pods};
    return singleSliceState(view, aliases, display, selected).map(role => ({...role, name: name + role.name}));
  }).flat();
}
