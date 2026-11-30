// Finite teaching examples for the existing docs player. No cluster timings or
// planner simulation: the states below illustrate safe transitions and holds.
// Run from any directory: node site/scripts/generate-canary-animations.mjs
import assert from 'node:assert/strict';
import {writeFile} from 'node:fs/promises';
import {compactDrawing} from './compact-animation-hits.mjs';

// The same six palettes and revision colors as the established docs scenes.
const themes = ['lws', 'lws-dark', 'mistral-light', 'mistral-dark', 'llm-d-light', 'llm-d-dark'];
const bg = ['#ffffff', '#101720', '#fbfbf8', '#101013', '#ffffff', '#16121a'];
const ink = ['#212121', '#e8edf4', '#171722', '#fafaf4', '#121619', '#e3e3e3'];
const muted = ['#666666', '#aab4c3', '#55555e', '#a1a1aa', '#4d4d4d', '#c1c7cd'];
const surface = ['#f3f6fa', '#202b3a', '#ebe9e0', '#27272b', '#f8edf8', '#24212a'];
const border = ['#bdc1c6', '#45546a', '#c9c9c4', '#474754', '#dde1e6', '#606770'];
const safe = ['#176b35', '#69db8c', '#176b35', '#69db8c', '#176b35', '#69db8c'];
const fills = [
  ['#326ce5', '#326ce5', '#ffaf01', '#ffaf01', '#7f317f', '#ca77ca'],
  ['#34a853', '#34a853', '#ff8204', '#ff8204', '#e783a7', '#e783a7'],
  ['#999999', '#999999', '#c4001d', '#e61300', '#ca77ca', '#e7c4e7'],
];
const labels = [
  ['#2858ba', '#8bb0ff', '#7b5401', '#ffaf01', '#7f317f', '#ca77ca'],
  ['#24783a', '#77d98b', '#933800', '#ff8204', '#7f317f', '#e783a7'],
  ['#666666', '#c0cad8', '#c4001d', '#ff6660', '#a044a0', '#e7c4e7'],
];
const roles = ['Prefill', 'Decode'];

class Scene {
  constructor(title, replacement = false) {
    this.replacement = replacement;
    this.drawing = {version: 1, width: 1920, height: 1080, title, themes,
      provenance: ['Illustrative group changes, not a recorded Kubernetes run.',
        'maxSurge 1 and maxUnavailable 0 per logical role. Starting groups do not provide Ready capacity.',
        'The controller may combine changes or use a different safe deletion order.'],
      source: {generator: 'site/scripts/generate-canary-animations.mjs'},
      primitives: [], frames: []};
    this.indices = new Map();
  }
  add(p) {
    const key = JSON.stringify(p);
    if (!this.indices.has(key)) {this.indices.set(key, this.drawing.primitives.length); this.drawing.primitives.push(p);}
    this.items.push(this.indices.get(key));
  }
  text(x, y, text, size = 28, fill = ink, bold = false, align = 'left', mono = false) {
    this.add({type: 'text', x, y, text, size, fill, bold, align, font: mono ? 'mono' : 'sans'});
  }
  rect(x, y, width, height, fill, radius = 0, stroke) {
    this.add({type: 'rect', x, y, width, height, fill, radius, ...(stroke ? {stroke, lineWidth: 2} : {})});
  }
  line(x1, y1, x2, y2, stroke, lineWidth = 2) {
    this.add({type: 'path', points: [[x1, y1], [x2, y2]], stroke, lineWidth});
  }
  hit(x, y, width, height, label, detail) {this.hits.push({x, y, width, height, label, detail});}
  frame({percent, counts, ready = counts, desired = [4, 8], admitted = desired, seconds = .4, cue, action, zero = false}) {
    this.items = []; this.hits = [];
    const target = this.replacement ? 2 : 1;
    const quota = admitted.map(d => percent === 100 ? d : percent === 0 ? 0 : Math.min(d - 1, Math.ceil(d * percent / 100)));
    const total = roles.map((_, i) => counts.reduce((sum, r) => sum + r[i], 0));
    const serving = roles.map((_, i) => ready.reduce((sum, r) => sum + (r.every(n => n > 0) ? r[i] : 0), 0));
    this.rect(0, 0, 1920, 1080, bg);
    this.text(960, 46, this.drawing.title, 38, ink, true, 'center');
    this.text(960, 94, 'maxSurge = 1 · maxUnavailable = 0 per role · Each square is one group', 25, muted, false, 'center');
    this.rect(48, 124, 1824, 66, surface, 10);
    this.text(74, 157, `canary.percent: ${percent}`, 31, ink, true, 'left', true);
    this.text(1845, 157, `Desired: ${desired[0]} Prefill + ${desired[1]} Decode`, 30, ink, false, 'right');
    const starts = this.replacement ? [365, 865, 1365] : [380, 1170];
    const names = this.replacement ? ['A · baseline stays fixed', 'B · previous canary', 'C · new canary'] : ['A · baseline', 'B · canary'];
    starts.forEach((x, revision) => this.text(x, 228, names[revision], 30, labels[revision], true));
    roles.forEach((role, i) => {
      const y = 275 + i * 112;
      this.text(60, y + 19, role, 32, ink, true);
      starts.forEach((x, revision) => {
        for (let n = 0; n < counts[revision][i]; n++) {
          const readyGroup = n < ready[revision][i], left = x + n * 60;
          this.rect(left, y, 48, 48, readyGroup ? fills[revision] : bg, 4, labels[revision]);
          if (!readyGroup) this.add({type: 'circle', x: left + 24, y: y + 24, radius: 2, fill: labels[revision]});
          this.hit(left, y, 48, 48, `${String.fromCharCode(65 + revision)} ${role} group ${n + 1}`,
            this.replacement && revision === 0 ? 'Same baseline group throughout B → C; its workload and Pod identities stay unchanged.' :
              readyGroup ? 'Ready. It contributes serving capacity only while every required role of this revision is Ready.' : 'Starting: requested, but not Ready capacity.');
        }
        const pending = counts[revision][i] - ready[revision][i];
        const count = counts[revision][i];
        const retained = !count && zero && revision === target;
        const label = retained ? 'LWS retained · replicas: 0' : `${count} ${count === 1 ? 'group' : 'groups'} · ${ready[revision][i]} Ready${pending ? ` · ${pending} starting` : ''}`;
        this.text(x, y + 74, label, 24, muted);
      });
    });
    this.text(60, 493, action, 26, ink);
    this.rect(1500, 481, 18, 18, ink, 3);
    this.text(1530, 491, 'Ready', 22, muted);
    this.rect(1660, 481, 18, 18, bg, 3, muted);
    this.text(1690, 491, 'Starting', 22, muted);

    this.rect(48, 526, 1824, 180, surface, 10, border);
    this.text(72, 607, 'Serving Ready / floor', 28, muted);
    this.text(72, 668, 'Requested / ceiling', 28, muted);
    roles.forEach((role, i) => {
      const x = 960 + i * 575;
      this.text(x, 558, role, 28, ink, true, 'center');
      this.text(x, 607, `${serving[i]} / ${admitted[i]}`, 38, serving[i] >= admitted[i] ? safe : muted, true, 'center');
      this.text(x, 668, `${total[i]} / ${admitted[i] + 1}`, 34, total[i] <= admitted[i] + 1 ? safe : muted, false, 'center');
      this.hit(x - 160, 579, 320, 55, `${role}: availability`,
        `${serving[i]} serving Ready groups; admitted-demand floor ${admitted[i]} because maxUnavailable is zero. Deferred queues demand during a partial canary. An Immediate increase can raise this floor before new groups start; that gap does not authorize deleting Ready capacity.`);
      this.hit(x - 160, 640, 320, 55, `${role}: surge`,
        `${total[i]} groups requested; admitted-demand ceiling ${admitted[i] + 1}. Existing excess after an Immediate reduction drains safely; the new ceiling does not require instant deletion.`);
    });
    this.text(60, 760, `${String.fromCharCode(65 + target)} · Ready groups / admitted demand`, 29, ink, true);
    this.text(1845, 760, percent === 100 ? 'Finalize at 100%' : `Hold ${percent}% · admitted ${admitted[0]} Prefill / ${admitted[1]} Decode`, 29, ink, true, 'right');
    roles.forEach((role, i) => {
      const y = 818 + i * 86, width = 1180;
      this.text(60, y, role, 28, ink, true);
      this.rect(370, y - 9, width, 18, surface, 3);
      this.rect(370, y - 9, width * Math.min(1, ready[target][i] / admitted[i]), 18, fills[target], 3);
      const marker = 370 + width * quota[i] / admitted[i];
      this.line(marker, y - 20, marker, y + 20, labels[target], 3);
      this.text(1845, y, `${ready[target][i]} / ${admitted[i]} Ready`, 29, ink, false, 'right');
      this.hit(370, y - 25, width, 50, `${role}: canary hold`,
        `Bar: ${ready[target][i]} Ready ${String.fromCharCode(65 + target)} groups out of ${admitted[i]} admitted. Marker: ${quota[i]} groups at the requested hold. Partial percentages round up while keeping both revisions.`);
    });
    this.text(370, 958, 'Marker = requested hold · Bars show Ready groups, not traffic weight', 23, muted);
    this.rect(48, 996, 1824, 66, surface, 10);
    this.text(960, 1029, cue, 28, ink, false, 'center');
    const caption = `${cue} ${action} canary.percent ${percent}; desired ${desired.join('/')} Prefill/Decode. ` +
      counts.map((r, revision) => `${String.fromCharCode(65 + revision)}: ${r.join('/')} groups, ${ready[revision].join('/')} Ready.`).join(' ') +
      ` Admitted demand ${admitted.join('/')}; serving Ready ${serving.join('/')}; floors ${admitted.join('/')}; requested ${total.join('/')}; ceilings ${admitted.map(d => d + 1).join('/')}. Illustrative timing.`;
    this.drawing.frames.push({duration: seconds, caption, items: this.items, hits: this.hits});
    // Catch teaching states that invent Ready groups.
    counts.forEach((r, revision) => r.forEach((n, i) => assert.ok(n >= ready[revision][i] && ready[revision][i] >= 0)));
  }
  async save(name) {
    const drawing = compactDrawing(this.drawing);
    await writeFile(new URL(`../static/animations/${name}.json`, import.meta.url), `${JSON.stringify(drawing)}\n`);
    console.log(`${name}: ${drawing.frames.length} frames, ${drawing.frames.reduce((sum, f) => sum + f.duration, 0).toFixed(1)}s`);
  }
}

const promotion = new Scene('Promote a canary · 0 → 25 → 50 → 100%');
const promote = (percent, a, b, action, pending = [0, 0], seconds = .75, cue = 'Wait for Ready replacements, then remove old groups.') =>
  promotion.frame({percent, counts: [a, b], ready: [a, b.map((n, i) => n - pending[i])], seconds, action, cue});
promote(0, [4, 8], [0, 0], 'Commit templates B and the initial hold together.', [0, 0], 3, 'Argo CD applies Git; DisaggregatedSet keeps the requested share.');
promote(25, [4, 8], [1, 1], 'Set 25%: start B in both roles.', [1, 1], 1.5);
promote(25, [4, 8], [1, 1], 'B becomes Ready in both roles.');
promote(25, [3, 7], [1, 1], 'Remove the replaced A groups.');
promote(25, [3, 7], [1, 2], 'Start the second B Decode.', [0, 1]);
promote(25, [3, 7], [1, 2], 'The new Decode becomes Ready.');
promote(25, [3, 6], [1, 2], 'Hold: 1 of 4 Prefill and 2 of 8 Decode are new.', [0, 0], 3, 'Hold at 25%: check the engine before promoting.');
promote(50, [3, 6], [2, 3], 'Set 50%: add the next replacements.', [1, 1], 1.1);
promote(50, [3, 6], [2, 3], 'The new groups become Ready.');
promote(50, [2, 5], [2, 3], 'Remove the replaced A groups.');
promote(50, [2, 5], [2, 4], 'Start the fourth B Decode.', [0, 1]);
promote(50, [2, 5], [2, 4], 'The new Decode becomes Ready.');
promote(50, [2, 4], [2, 4], 'Hold: half of each role is new.', [0, 0], 3, 'Hold at 50%: the same percentage applies to both roles.');
promote(100, [2, 4], [3, 5], 'Set 100%: continue the rollout.', [1, 1], 1.1);
promote(100, [2, 4], [3, 5], 'The new groups become Ready.');
promote(100, [1, 3], [3, 5], 'Remove the replaced A groups.');
promote(100, [1, 3], [4, 6], 'Start the next replacements.', [1, 1]);
promote(100, [1, 3], [4, 6], 'The new groups become Ready.');
promote(100, [1, 2], [4, 6], 'A’s last Prefill stays with its Decode.', [0, 0], 1.5);
promote(100, [1, 2], [4, 7], 'Start the next B Decode.', [0, 1]);
promote(100, [1, 2], [4, 7], 'The new Decode becomes Ready.');
promote(100, [1, 1], [4, 7], 'One old group remains in each role.');
promote(100, [1, 1], [4, 8], 'Start the final B Decode.', [0, 1]);
promote(100, [1, 1], [4, 8], 'B is fully Ready; A’s last groups can leave.');
promote(100, [0, 0], [4, 8], 'No A groups remain; wait for its empty LWS objects to disappear.', [0, 0], 3, 'During cleanup: status.canary remains, settled=false. A new partial canary is rejected.');
promote(100, [0, 0], [4, 8], 'Cleanup finished: status.canary is absent; B is the next baseline.', [0, 0], 3, 'Next release: commit C’s templates with its initial hold. Rollback uses a Git revert.');
await promotion.save('canary-promotion');

const replacement = new Scene('Replace canary B with C · keep baseline A', true);
const replace = (b, c, action, pending = [0, 0], seconds = .8, cue = 'A keeps its own half; B rolls to C within the other half.') =>
  replacement.frame({percent: 50, counts: [[2, 4], b, c], ready: [[2, 4], b, c.map((n, i) => n - pending[i])], seconds, action, cue});
replace([2, 4], [0, 0], 'Change templates B → C; leave canary.percent at 50.', [0, 0], 3);
replace([2, 4], [1, 1], 'Start C in both roles.', [1, 1], 2);
replace([2, 4], [1, 1], 'C becomes Ready in both roles.', [0, 0], 1);
replace([1, 3], [1, 1], 'Remove the replaced B groups.');
replace([1, 3], [2, 2], 'Start the next C replacements.', [1, 1]);
replace([1, 3], [2, 2], 'The new C groups become Ready.');
replace([1, 2], [2, 2], 'Keep B’s last Prefill while its Decode remains.', [0, 0], 2.5);
replace([1, 2], [2, 3], 'Start another C Decode.', [0, 1]);
replace([1, 2], [2, 3], 'The new C Decode becomes Ready.');
replace([1, 1], [2, 3], 'One B group remains in each role.');
replace([1, 1], [2, 4], 'Start the final C Decode.', [0, 1]);
replace([1, 1], [2, 4], 'C can now serve the entire canary half.', [0, 0], 1);
replace([0, 0], [2, 4], 'Hold again: A + C, each at 50%.', [0, 0], 4, 'A kept the same groups, LWS objects and Pod UIDs throughout.');
await replacement.save('canary-replacement');

const scaling = new Scene('Autoscale a canary · keep the 25% split');
const scale = (desired, a, b, action, seconds, ready = [a, b], cue = 'Immediate scaling resizes both revisions; Deferred queues demand changes.') =>
  scaling.frame({percent: 25, desired, counts: [a, b], ready, seconds, action, cue});
scale([4, 8], [3, 6], [1, 2], 'Start from a Ready 25% hold.', 3);
scale([8, 16], [3, 6], [1, 2], 'Autoscaler doubles desired: 4/8 → 8/16.', 3, undefined, 'More demand raises the floor; keep existing groups while new capacity starts.');
scale([8, 16], [6, 12], [1, 2], 'Grow A to its new 75% share.', 2, [[3, 6], [1, 2]], 'Both shares grow. Starting groups do not yet supply Ready capacity.');
scale([8, 16], [6, 12], [1, 2], 'The restored A groups become Ready.', 1);
scale([8, 16], [6, 12], [2, 4], 'Grow B to its new 25% share.', 2, [[6, 12], [1, 2]]);
scale([8, 16], [6, 12], [2, 4], 'Hold: 6 + 2 Prefill, 12 + 4 Decode.', 3);
scale([4, 8], [6, 12], [2, 4], 'Autoscaler halves desired: 8/16 → 4/8.', 2.5, undefined, 'Existing excess drains safely; the new ceiling is not an instant deletion order.');
scale([4, 8], [6, 12], [1, 2], 'Reduce B to the smaller canary share.', 1.5);
scale([4, 8], [3, 6], [1, 2], 'Reduce A to the smaller baseline share.', 3.5, undefined, 'Back to 3 + 1 Prefill and 6 + 2 Decode: still a 25% canary.');
await scaling.save('canary-scaling');

const deferred = new Scene('Deferred scaling · queue demand, keep promoting');
const defer = (percent, desired, a, b, action, seconds, cue, ready = [a, b]) =>
  deferred.frame({percent, desired, admitted: [4, 8], counts: [a, b], ready, action, seconds, cue});
defer(25, [4, 8], [3, 6], [1, 2], 'Start at 25%; both scaling directions are Deferred.', 3, 'Admitted demand: 4 Prefill / 8 Decode.');
defer(25, [8, 16], [3, 6], [1, 2], 'Ask for 8/16. The request is queued; neither share grows.', 4, 'Status shows the new request, but settled=false; Argo CD stays Progressing.');
defer(50, [8, 16], [3, 6], [2, 3], 'Promote to 50% at the admitted 4/8 size.', 2, 'Deferred holds demand, not rollout progress.', [[3, 6], [1, 2]]);
defer(50, [8, 16], [3, 6], [2, 3], 'The replacements become Ready.', 1, 'Readiness and availability budgets still apply.');
defer(50, [8, 16], [2, 5], [2, 3], 'Remove the replaced A groups.', 1, 'The admitted floor remains 4 Prefill / 8 Decode.');
defer(50, [8, 16], [2, 5], [2, 4], 'Start the fourth B Decode.', 1, 'Fill the 50% share at admitted demand.', [[2, 5], [2, 3]]);
defer(50, [8, 16], [2, 5], [2, 4], 'The fourth B Decode becomes Ready.', 1, 'The next A Decode can leave safely.');
defer(50, [8, 16], [2, 4], [2, 4], '50% reached at 4/8. The larger demand is still queued.', 3, 'Only Immediate applies demand changes during a partial canary.');
defer(50, [2, 4], [2, 4], [2, 4], 'Ask for 2/4 instead. Deferred queues this reduction too.', 4, 'Keep admitted counts. Do not restart or delete groups for queued demand.');
defer(50, [4, 8], [2, 4], [2, 4], 'Return demand to 4/8: the requested step is now settled.', 4, 'CanaryHeld → Healthy. Switch to Immediate or finish at 100% to admit queued demand.');
await deferred.save('canary-deferred');

// Whole-slice examples show settled states only: each selected slice still
// performs a budgeted rollout internally, rather than switching atomically.
const slices = new Scene('Whole-slice canary · keep Prefill and Decode together');
slices.drawing.provenance = ['Illustrative settled states, not a recorded Kubernetes run.',
  'Eight slices, each with one Prefill and one Decode group. Each selected slice rolls using its own readiness and rollout budgets.'];
for (const [percent, selected, revision, cue] of [
  [0, 0, 'B', 'Commit B’s templates with dimension: Slices and percent: 0. All eight slices stay on A.'],
  [25, 2, 'B', 'Promote to 25%: two complete slices run B; six keep A.'],
  [50, 4, 'B', 'Promote to 50%: four slices run B. A percentage decrease is rejected.'],
  [50, 4, 'C', 'Change B’s templates to C at 50%: only the selected four slices roll to C.'],
  [100, 8, 'C', 'Promote to 100% and finish cleanup: all slices run C; C becomes the next baseline.'],
]) {
  slices.items = []; slices.hits = [];
  slices.rect(0, 0, 1920, 1080, bg);
  slices.text(960, 58, slices.drawing.title, 38, ink, true, 'center');
  slices.text(960, 110, 'Eight Static slices · one Prefill + one Decode group per slice', 28, muted, false, 'center');
  slices.rect(48, 146, 1824, 76, surface, 10);
  slices.text(80, 184, `canary: {percent: ${percent}, dimension: Slices}`, 30, ink, true, 'left', true);
  for (let index = 0; index < 8; index++) {
    const name = index < selected ? revision : 'A';
    const color = name.charCodeAt(0) - 65;
    const x = 66 + index % 4 * 450, y = 270 + Math.floor(index / 4) * 264;
    slices.rect(x, y, 438, 236, surface, 12, labels[color]);
    slices.text(x + 24, y + 34, `Slice ${index}`, 28, ink, true);
    slices.text(x + 412, y + 34, name, 32, labels[color], true, 'right');
    ['Prefill', 'Decode'].forEach((role, i) => {
      slices.rect(x + 103 + i * 144, y + 76, 72, 72, fills[color], 7);
      slices.text(x + 139 + i * 144, y + 184, role, 25, ink, false, 'center');
    });
    slices.hit(x, y, 438, 236, `Slice ${index}: ${name}`, 'Both required roles belong to the same revision. The diagram shows the Ready end state, not an instantaneous cutover.');
  }
  slices.text(960, 844, `${8 - selected} slices on A · ${selected} slices on ${revision}`, 36, ink, true, 'center');
  slices.text(960, 908, 'No slice autoscaling. Changing dimension or slice count during a partial hold is rejected.', 27, muted, false, 'center');
  slices.rect(48, 974, 1824, 82, surface, 10);
  slices.text(960, 1015, cue, 27, ink, false, 'center');
  slices.drawing.frames.push({duration: 4, caption: `${cue} Settled states: ${8 - selected} A slices, ${selected} ${revision} slices. Each contains one Prefill and one Decode group.`, items: slices.items, hits: slices.hits});
}
await slices.save('canary-slices');
