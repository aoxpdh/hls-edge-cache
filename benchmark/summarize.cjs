const assert = require('node:assert/strict');
const fs = require('node:fs/promises');
const path = require('node:path');

const BASELINE = 'startup-reserved';
const EXPERIMENTAL = 'startup+init-reserved';

function median(values) {
  const sorted = [...values].sort((a, b) => a - b);
  const middle = Math.floor(sorted.length / 2);
  return sorted.length % 2 ? sorted[middle] : (sorted[middle - 1] + sorted[middle]) / 2;
}

async function summarize(filename) {
  const records = (await fs.readFile(filename, 'utf8')).trim().split('\n').map(line => JSON.parse(line));
  const [metadata, ...runs] = records;
  const pairCount = metadata.requestedPairsPerScenario;
  assert.equal(metadata.type, 'metadata');
  assert.equal(runs.length, metadata.scenarios.length * pairCount * 2, 'Incomplete input');
  assert(runs.every(run => run.type === 'run'), 'Failed trials cannot be summarized as valid runs');
  const csv = ['scenario,clip,origin_delay_ms,pressure_mib,pair,first_policy,baseline_ms,opt_in_ms,paired_gain_ms,baseline_startup_origin_fetches,opt_in_startup_origin_fetches'];
  const totals = [];
  for (const scenario of metadata.scenarios) {
    const candidates = runs.filter(run => run.scenario === scenario.id);
    assert.equal(candidates.length, pairCount * 2);
    const baselineTimes = [];
    const optInTimes = [];
    const gains = [];
    for (let pair = 1; pair <= pairCount; pair++) {
      const matched = candidates.filter(run => run.pair === pair).sort((a, b) => a.order - b.order);
      assert.deepEqual(matched.map(run => run.order), [1, 2]);
      assert.deepEqual(matched.map(run => run.policy),
        pair % 2 ? [BASELINE, EXPERIMENTAL] : [EXPERIMENTAL, BASELINE]);
      const baseline = matched.find(run => run.policy === BASELINE);
      const optIn = matched.find(run => run.policy === EXPERIMENTAL);
      const gain = baseline.firstFrameMs - optIn.firstFrameMs;
      const misses = run => Object.values(run.startup).filter(status => status === 'MISS').length;
      baselineTimes.push(baseline.firstFrameMs);
      optInTimes.push(optIn.firstFrameMs);
      gains.push(gain);
      csv.push([scenario.id, scenario.clip, scenario.delayMs, scenario.pressureMiB, pair,
        matched[0].policy, baseline.firstFrameMs, optIn.firstFrameMs, gain.toFixed(1),
        misses(baseline), misses(optIn)].join(','));
    }
    totals.push({
      scenario: scenario.id, clip: scenario.clip, originDelayMs: scenario.delayMs,
      pressureMiB: scenario.pressureMiB, pairs: pairCount,
      baselineMedianMs: +median(baselineTimes).toFixed(1), optInMedianMs: +median(optInTimes).toFixed(1),
      pairedMedianGainMs: +median(gains).toFixed(1), optInFaster: gains.filter(value => value > 0).length,
      tied: gains.filter(value => value === 0).length,
      minGainMs: +Math.min(...gains).toFixed(1), maxGainMs: +Math.max(...gains).toFixed(1),
    });
  }
  const directory = path.dirname(filename);
  await fs.writeFile(path.join(directory, 'pairs.csv'), csv.join('\n') + '\n');
  await fs.writeFile(path.join(directory, 'summary.json'), JSON.stringify(totals, null, 2) + '\n');
  return totals;
}

module.exports = { summarize };

if (require.main === module) {
  summarize(process.argv[2]).then(console.table).catch(error => {
    console.error(error);
    process.exitCode = 1;
  });
}
