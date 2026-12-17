/** Presentation only: no interpolation of Pod states or controller decisions. */
export const roleChangeTitles = {
  'role-split': '1 → 2 roles: 8 Aggregate → 3 Prefill + 5 Decode',
  'role-add': '2 → 3 roles: Add Encode to Prefill + Decode',
};

export function buildRoleChangeTimeline(scenario) {
  if (!roleChangeTitles[scenario.id.split('--')[0]]) throw new Error('Expected a role-change scenario');
  const moments = [];
  let time = 0, index = null, frame = null, previous, visited = 0;
  let phase = 'Create the original role set and wait for readiness.', phaseIndex = -1;
  const push = (card, duration, held = true) => {
    moments.push({start: time, end: time + duration, frameIndex: index, frame,
      step: {title: phase}, stepIndex: Math.max(0, phaseIndex), card: {...card, key: `${scenario.id}/${moments.length}`}, noNewObservation: held});
    time += duration;
  };
  push({heading: 'Change the number of roles', kind: 'intro', lines: [
    'Recorded controller workloads: one Pod per group; maxSurge=2, maxUnavailable=0.',
    scenario.id.startsWith('role-split')
      ? '8 Aggregate Pods become 3 Prefill + 5 Decode. At least 7 Aggregate stay Ready while Decode loads.'
      : 'A keeps both Prefill and Decode Ready while B is missing Encode.',
    'Routing changes and in-flight request draining are outside this test.',
  ]}, 6);
  for (const step of scenario.steps) {
    if (/^(Start with|Replace one|Add Encode|Keep .* loading|Release .* and finish)/.test(step.title)) {
      phase = step.title; phaseIndex++;
      push({heading: 'Scenario trigger', kind: 'trigger', lines: [phase]}, 3);
    }
    for (const next of step.frame_indices) {
      if (next !== visited++) throw new Error('Every selected API observation must appear once, in order');
      index = next; frame = scenario.frames[index];
      const requested = frame.roles.filter(role => role.desired != null).map(role => `${role.name}=${role.desired}`);
      const state = JSON.stringify([frame.roles, frame.events]);
      const errors = (scenario.read_errors_at ?? []).filter(t => t <= frame.elapsed && t > (scenario.frames[index - 1]?.elapsed ?? -Infinity));
      const lines = [`Requested roles: ${requested.join(' + ') || 'not observed yet'}.`, phase];
      if (frame.events?.length) lines.push(`Recorded Events: ${frame.events.join(', ')}.`);
      if (errors.length) lines.push('An API read failed before this successful observation.');
      push({heading: 'Observed state', kind: 'observed', lines}, errors.length ? 4 : state === previous ? .15 : 1.1, false);
      previous = state;
    }
    if (step.checks?.passed === false) {
      const lines = step.checks.pages?.flat() ?? step.checks.lines ?? ['Checkpoint failed.'];
      for (let i = 0; i < lines.length; i += 3) push({heading: 'Recorded checkpoint failed',
        kind: 'check', verdict: false, lines: lines.slice(i, i + 3)}, 6);
    }
  }
  if (visited !== scenario.frames.length) throw new Error('Missing API observations');
  const passed = scenario.outcome.passed;
  const lines = passed === true
    ? ['PASS: A stayed Ready while B lacked a required Ready role.', 'The final target role set is Ready; no old Pods remain.']
    : [scenario.outcome.detail, scenario.outcome.error].filter(Boolean);
  if (passed === true && scenario.outcome.error) lines.push(scenario.outcome.error);
  if ((scenario.read_errors_at ?? []).some(t => t > (frame?.elapsed ?? -Infinity))) lines.push('A failed API read was recorded after the last successful view.');
  push({heading: 'Recorded outcome', kind: 'outcome', verdict: passed, lines}, 6);
  return {moments, duration: time};
}
