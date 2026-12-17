#!/usr/bin/env node
/** Export live role changes through the standalone normalizer and Canvas renderer.
 * Both the renderer checkout and original evidence remain unchanged.
 */
import {createHash} from 'node:crypto';
import {createRequire} from 'node:module';
import {mkdtemp, mkdir, readFile, writeFile, rm} from 'node:fs/promises';
import {tmpdir} from 'node:os';
import {resolve, join, dirname} from 'node:path';
import {pathToFileURL, fileURLToPath} from 'node:url';
import {parseArgs} from 'node:util';
import {gzipSync} from 'node:zlib';
import {roleChangeTitles, buildRoleChangeTimeline} from './role-change-presentation.mjs';
import {compactDrawing} from './compact-animation-hits.mjs';

const {values: options} = parseArgs({options: {renderer: {type: 'string'}, run: {type: 'string'}}});
if (!options.renderer || !options.run) throw new Error('Usage: node site/scripts/export-role-change-recordings.mjs --renderer /path/to/disaggregatedset-trace-player --run /path/to/harness/run');
const renderer = resolve(options.renderer), run = resolve(options.run);
const site = resolve(dirname(fileURLToPath(import.meta.url)), '..');
const sha256 = data => createHash('sha256').update(data).digest('hex');
const require = createRequire(join(renderer, 'package.json'));
const {chromium} = require('@playwright/test');
const {createServer} = await import(pathToFileURL(require.resolve('vite')).href);
const {normalizeCapture} = await import(pathToFileURL(join(renderer, 'scripts/normalize-trace.mjs')).href);
const staging = await mkdtemp(join(tmpdir(), 'lws-role-changes-'));
let server, browser;
try {
  const sourceHashes = {};
  const read = async file => {
    const bytes = await readFile(join(run, file)); sourceHashes[file] = sha256(bytes); return bytes;
  };
  const jsonl = bytes => bytes.toString().trim().split('\n').filter(Boolean).map(line => JSON.parse(line));
  const actions = jsonl(await read('film-recording/actions.jsonl'));
  const results = JSON.parse(await read('results.json')).filter(r => roleChangeTitles[r.case]);
  if (!results.length) throw new Error('No completed role-change scenarios in this run');
  // Reset can still observe the preceding test's workloads. Start at this case's
  // first explicit checkpoint, retaining every subsequent successful API view.
  const starts = new Map(results.map(r => {
    const id = `${r.case}--${r.identity}--${r.policy}`;
    const action = actions.find(a => a.caseId === id && a.kind === 'checkpoint' && a.phase === 'start' && a.args?.[0] === 'Start with the original role set.');
    if (!action) throw new Error(`Missing initial checkpoint: ${id}`);
    return [id, action.time];
  }));
  await mkdir(join(staging, 'film-recording'));
  await writeFile(join(staging, 'film-recording/metadata.json'), await read('film-recording/metadata.json'));
  await writeFile(join(staging, 'results.json'), JSON.stringify(results));
  for (const name of ['actions', 'snapshots', 'events']) {
    let rows;
    try { rows = name === 'actions' ? actions : jsonl(await read(`film-recording/${name}.jsonl`)); }
    catch (error) { if (name === 'events' && error.code === 'ENOENT') continue; throw error; }
    const selected = rows.filter(row => starts.has(row.caseId) && (row.startedAt ?? row.time) >= starts.get(row.caseId));
    await writeFile(join(staging, `film-recording/${name}.jsonl`), selected.map(row => JSON.stringify(row)).join('\n') + '\n');
  }
  for (const result of results) {
    const directory = `${result.case}-${result.identity.toLowerCase()}-${result.policy.toLowerCase()}`;
    await mkdir(join(staging, directory));
    await writeFile(join(staging, directory, 'observer.jsonl'), await read(`${directory}/observer.jsonl`));
  }
  const {trace} = await normalizeCapture(staging, {compact: false});
  trace.provenance.notes.push('Each example starts at its first role-set checkpoint. Previous-test cleanup before that checkpoint is excluded; every subsequent successful API view is retained.',
    'Controller workload readiness is measured. Inference routing and in-flight request draining are not tested.');
  const rendererHashes = {};
  for (const file of ['src/render.ts', 'src/model.ts', 'src/metrics.ts', 'src/themes.ts', 'src/types.ts',
    'src/shared/types.ts', 'src/shared/themes.ts', 'tools/prepared-drawing.mjs',
    'scripts/normalize-trace.mjs', 'scripts/raw-state.mjs', 'scripts/trace-files.mjs', 'scripts/trace-narrative.mjs']) {
    rendererHashes[file] = sha256(await readFile(join(renderer, file)));
  }
  const presentationHash = sha256(await readFile(new URL('./role-change-presentation.mjs', import.meta.url)));
  const exporterHash = sha256(await readFile(fileURLToPath(import.meta.url)));
  server = await createServer({root: renderer, server: {host: '127.0.0.1', port: 0}, logLevel: 'error'});
  await server.listen();
  browser = await chromium.launch({channel: process.env.PLAYWRIGHT_CHANNEL || undefined});
  const page = await browser.newPage({viewport: {width: 1920, height: 1080}});
  await page.goto(server.resolvedUrls.local[0]);
  await page.evaluate(() => document.fonts.ready);
  const entries = [];
  for (const scenario of trace.scenarios) {
    scenario.title = roleChangeTitles[scenario.id.split('--')[0]];
    const timeline = buildRoleChangeTimeline(scenario);
    const {drawing, comparisons} = await page.evaluate(async ({scenario, timeline}) => {
      const {renderFrame, getScenarioLayout} = await import('/src/render.ts');
      const {getTheme} = await import('/src/themes.ts');
      const {PREPARED_THEME_IDS, recordDrawing, combineThemes, primitiveDictionary, paintPrepared, changedPixels} = await import('/tools/prepared-drawing.mjs');
      const layout = getScenarioLayout(scenario), dictionary = primitiveDictionary();
      const canvas = document.createElement('canvas'); canvas.width = 1920; canvas.height = 1080;
      const ctx = canvas.getContext('2d', {willReadFrequently: true});
      const themes = PREPARED_THEME_IDS.map(getTheme);
      const input = (moment, theme) => ({scenario, scenarioIndex: 0, scenarioCount: 1, moment, theme, layout});
      const frames = timeline.moments.map(moment => {
        const recordings = themes.map(theme => recordDrawing({render: ctx => renderFrame(ctx, input(moment, theme))}, moment.start, theme, ctx));
        if (recordings.some(r => JSON.stringify(r.hits) !== JSON.stringify(recordings[0].hits))) throw new Error('Theme hit regions differ');
        return {duration: moment.end - moment.start,
          caption: [scenario.title, moment.card.heading, ...moment.card.lines,
            moment.frame ? `API observation +${moment.frame.elapsed}s` : 'No API observation yet'].join('\n'),
          items: combineThemes(...recordings.map(r => r.primitives)).map(p => dictionary.add(p)),
          hits: recordings[0].hits.map(({x, y, width, height, label, detail}) => ({x, y, width, height, label, detail})),
          source: {observation: moment.frameIndex, heldObservation: moment.noNewObservation}};
      });
      const drawing = {version: 1, width: 1920, height: 1080,
        title: `${scenario.title} · ${scenario.identity} · ${scenario.policy}`, themes: [...PREPARED_THEME_IDS], primitives: dictionary.values, frames};
      const copy = document.createElement('canvas'); copy.width = 1920; copy.height = 1080;
      const replay = copy.getContext('2d', {willReadFrequently: true});
      let comparisons = 0;
      for (const [i, theme] of themes.entries()) for (const moment of timeline.moments) {
        ctx.clearRect(0, 0, 1920, 1080); replay.clearRect(0, 0, 1920, 1080);
        renderFrame(ctx, input(moment, theme)); paintPrepared(replay, drawing, moment.start, i);
        if (changedPixels(ctx.getImageData(0, 0, 1920, 1080).data, replay.getImageData(0, 0, 1920, 1080).data)) throw new Error('Prepared replay differs from source renderer');
        comparisons++;
      }
      return {drawing, comparisons};
    }, {scenario, timeline});
    drawing.provenance = trace.provenance;
    drawing.source = {scenario: scenario.id, observations: scenario.frames.length, outcome: scenario.outcome,
      sourceHashes, rendererHashes, presentationHash, exporterHash, verifiedRenders: comparisons,
      finalRoles: scenario.frames.at(-1).roles, evidence: 'Live API observations, from initial role-set checkpoint through final outcome. Every selected observation is retained.'};
    const bytes = Buffer.from(JSON.stringify(compactDrawing(drawing)) + '\n');
    if (bytes.length > 16 * 1024 * 1024) throw new Error('Drawing exceeds 16 MiB');
    const source = `/trace-player/scenarios/role-changes/${scenario.id}.json.gz`;
    await mkdir(join(site, 'static/trace-player/scenarios/role-changes'), {recursive: true});
    await writeFile(join(site, 'static', source), gzipSync(bytes, {level: 9}));
    entries.push({id: scenario.id, title: drawing.title, source});
    console.log(JSON.stringify({id: scenario.id, observations: scenario.frames.length, seconds: timeline.duration, bytes: bytes.length, comparisons}));
  }
  const manifest = join(site, 'data/trace_player.json'), catalog = JSON.parse(await readFile(manifest));
  const previous = catalog.find(g => g.id === 'role-changes');
  const group = {id: 'role-changes', title: 'Role Changes', scenarios: [...(previous?.scenarios ?? []).filter(s => !entries.some(e => e.id === s.id)), ...entries]};
  const order = Object.keys(roleChangeTitles).flatMap(family => ['Ordinal', 'Hash'].map(identity => `${family}--${identity}--Deferred`));
  group.scenarios.sort((a, b) => order.indexOf(a.id) - order.indexOf(b.id));
  if (previous) catalog[catalog.indexOf(previous)] = group; else catalog.splice(catalog.findIndex(g => g.id === 'docs'), 0, group);
  await writeFile(manifest, JSON.stringify(catalog, null, 2) + '\n');
} finally {
  await browser?.close(); await server?.close(); await rm(staging, {recursive: true, force: true});
}
