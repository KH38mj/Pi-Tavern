// Directed contract tests for the W4 activity diagnostic report helper.
// Runs with `node scripts/test-activity-report.mjs`; imports the shipped ES module.
import assert from 'node:assert/strict';
import path from 'node:path';
import { pathToFileURL } from 'node:url';

const staticDir = path.resolve(import.meta.dirname, '..', 'internal/webui/static');
const mod = await import(pathToFileURL(path.join(staticDir, 'activity-report.js')).href);
const { activityReport } = mod;

const sentinels = [
  'RUN_SECRET', 'SESSION_SECRET', 'CALL_SECRET', 'CANDIDATE_SECRET',
  'MODEL_SECRET', 'mcp__secret_tool', 'shell_exec', 'PRICE_STRING',
  'C:\\Users\\secret', 'RAW_RESULT', 'RAW_ARG', 'password=secret', 'provider-usd-v1'
];

// 1. Normal mixed ledger: activity-only run, attempts-only run, merged run.
const usage = {
  sessionId: 'SESSION_SECRET',
  attempts: [
    {
      runId: 'run-1', attempt: 1, purpose: 'main', protocol: 'pi', status: 'success',
      input: 120, read: 40, write: 5, output: 30, costUsd: 0.0123,
      priceVersion: 'PRICE_STRING', model: 'MODEL_SECRET', createdAt: 1700000000000,
      recalls: [{ id: 9, reason: 'RAW_RESULT', text: 'RAW_RESULT' }]
    },
    {
      runId: 'run-1', attempt: 2, purpose: 'tool', protocol: 'pi', status: 'error',
      input: 80, read: 20, write: 0, output: 10, costUsd: null, createdAt: 1700000001000
    },
    {
      runId: 'run-only-attempt', attempt: 1, purpose: 'retry', protocol: 'chat', status: 'cancelled',
      input: 7, read: 0, write: 0, output: null, costUsd: 0
    }
  ],
  activity: [{
    runId: 'run-1', story: 'committed', turnId: 7, candidateId: 'CANDIDATE_SECRET',
    varEventId: 3, startedAt: 1700000000000, endedAt: 1700000004000,
    externalPending: 1, externalReturned: 2, externalUnknown: 3,
    tools: [
      { seq: 1, kind: 'update_vars', permission: 'write', status: 'returned', startedAt: 1, endedAt: 2, callId: 'CALL_SECRET', args: { secret: 'RAW_ARG' }, result: 'RAW_RESULT' },
      { seq: 2, kind: 'mcp__secret_tool', permission: 'FORGED', status: 'FORGED_STATUS', startedAt: 1, endedAt: 0, toolName: 'shell_exec' }
    ],
    truncated: false,
    raw: { nested: 'RAW_ARG' }
  }, {
    runId: 'run-activity-only', story: 'staging', turnId: 0, candidateId: '',
    startedAt: 1700000001000, endedAt: 0,
    tools: [{ seq: 1, kind: 'card_lore', permission: 'read', status: 'running', startedAt: 1, endedAt: 0 }],
    truncated: false
  }]
};

const report = activityReport(usage);
assert.equal(JSON.stringify(JSON.parse(JSON.stringify(report))) !== '', true, 'JSON round-trips');
const blob = JSON.stringify(report);
for (const secret of sentinels) {
  assert.equal(blob.includes(secret), false, 'never echoes sentinel ' + secret);
}
assert.equal(report.runs.length, 3);
assert.equal(report.truncated.runs, false);
assert.equal(report.truncated.tools, false);
assert.equal(report.runs[0].index, 1, 'anonymous run ordinal');
assert.equal(report.runs[1].index, 2);
assert.equal(report.runs[2].index, 3);
assert.equal(report.runs[0].story, 'committed');
assert.equal(report.runs[1].story, 'staging');
assert.equal(report.runs[2].story, 'unknown', 'attempts-only run has no guessed story');

const merged = report.runs[0];
assert.deepEqual(merged.tools, [
  { index: 1, kind: 'update_vars', status: 'returned' },
  { index: 2, kind: 'other', status: 'unknown' }
]);
assert.deepEqual(merged.external, { pending: 1, returned: 2, unknown: 3 });
assert.deepEqual(merged.usage, { input: 200, read: 60, write: 5, output: 40 });
assert.deepEqual(merged.attempts, { success: 1, error: 1, cancelled: 0, pending: 0, unknown: 0 });

const activityOnly = report.runs[1];
assert.deepEqual(activityOnly.usage, { input: null, read: null, write: null, output: null }, 'missing attempts never become zero');
assert.deepEqual(activityOnly.attempts, { success: 0, error: 0, cancelled: 0, pending: 0, unknown: 0 });
assert.deepEqual(activityOnly.external, { pending: 0, returned: 0, unknown: 0 });
assert.deepEqual(activityOnly.tools, [{ index: 1, kind: 'card_lore', status: 'running' }]);

const attemptOnly = report.runs[2];
assert.deepEqual(attemptOnly.tools, []);
assert.deepEqual(attemptOnly.usage, { input: 7, read: 0, write: 0, output: null }, 'one unknown counter nulls only that field');
assert.deepEqual(attemptOnly.attempts, { success: 0, error: 0, cancelled: 1, pending: 0, unknown: 0 });
assert.deepEqual(Object.keys(merged).sort(), ['attempts', 'external', 'index', 'story', 'tools', 'toolsTruncated', 'usage']);
assert.deepEqual(Object.keys(report).sort(), ['runs', 'truncated']);

// 2. Missing or malformed top-level input never throws and never guesses.
for (const bad of [undefined, null, 'usage', 42, [], { attempts: 'nope' }, { activity: {} }, {
  attempts: [null, 'x', 3, { runId: 'ok', status: 'success', input: '120', read: -1, write: 1.5, output: 2n }],
  activity: [null, 'x', { runId: { bad: 'RAW_ARG' } }, { runId: '' }, { runId: 'ok', story: 'FORGED_STORY', tools: 'nope' }]
}]) {
  const out = activityReport(bad);
  const text = JSON.stringify(out);
  assert.equal(typeof text, 'string');
  for (const secret of sentinels) assert.equal(text.includes(secret), false, 'malformed never echoes ' + secret);
  assert.equal(Array.isArray(out.runs), true);
  assert.equal(out.runs.length <= 100, true);
}
assert.deepEqual(activityReport(undefined), { runs: [], truncated: { runs: false, tools: false } });
assert.deepEqual(activityReport({ attempts: [], activity: [] }), { runs: [], truncated: { runs: false, tools: false } });
const mixed = activityReport({
  attempts: [
    { runId: 'ok', status: 'success', input: '120', read: -1, write: 1.5, output: 2n },
    { runId: 'ok', status: 'FORGED', input: 4, read: 1, write: 1, output: 1 },
    { runId: 'ok', input: 4, read: 1, write: 1, output: 1 }
  ],
  activity: [{ runId: 'ok', story: 'FORGED_STORY', externalPending: -2, externalReturned: '3', externalUnknown: 2n, tools: [null, { kind: '__proto__', status: 'constructor' }] }]
});
assert.equal(mixed.runs.length, 1);
assert.equal(mixed.runs[0].story, 'unknown');
assert.deepEqual(mixed.runs[0].external, { pending: null, returned: null, unknown: null }, 'corrupt counts are null, never zero');
assert.deepEqual(mixed.runs[0].usage, { input: null, read: null, write: null, output: null }, 'one bad counter nulls the field');
assert.deepEqual(mixed.runs[0].attempts, { success: 1, error: 0, cancelled: 0, pending: 0, unknown: 2 });
assert.deepEqual(mixed.runs[0].tools, [
  { index: 1, kind: 'other', status: 'unknown' },
  { index: 2, kind: 'other', status: 'unknown' }
]);

// 3. Prototype-pollution style keys stay isolated and are never emitted.
const proto = activityReport({
  attempts: [
    { runId: '__proto__', status: 'error', input: 1, read: 1, write: 1, output: 1 },
    { runId: 'constructor', status: 'pending', input: 2, read: 2, write: 2, output: 2 },
    { runId: 'hasOwnProperty', status: 'success', input: 3, read: 3, write: 3, output: 3 }
  ],
  activity: [
    { runId: '__proto__', story: 'rejected', tools: [{ kind: 'toString', status: 'valueOf' }] },
    { runId: 'constructor', story: 'revoked', externalUnknown: 1 },
    { runId: 'hasOwnProperty', story: 'staging' }
  ]
});
const protoBlob = JSON.stringify(proto);
for (const key of ['__proto__', 'constructor', 'hasOwnProperty', 'toString', 'valueOf']) {
  assert.equal(protoBlob.includes(key), false, 'prototype key never emitted: ' + key);
}
assert.equal(Object.prototype.polluted, undefined);
assert.equal(proto.runs.length, 3);
assert.deepEqual(proto.runs.map(r => r.story), ['rejected', 'revoked', 'staging']);
assert.deepEqual(proto.runs.map(r => JSON.stringify(r.usage)), [
  '{"input":1,"read":1,"write":1,"output":1}',
  '{"input":2,"read":2,"write":2,"output":2}',
  '{"input":3,"read":3,"write":3,"output":3}'
]);
assert.deepEqual(proto.runs.map(r => r.attempts.error + r.attempts.pending + r.attempts.success), [1, 1, 1]);

// 4. Duplicate runIds aggregate internally; caps keep first 100 runs and 100 tools.
const duplicate = activityReport({
  attempts: [
    { runId: 'dup', status: 'success', input: 10, read: 1, write: 1, output: 1 },
    { runId: 'dup', status: 'error', input: 5, read: 2, write: 3, output: 4 }
  ],
  activity: [
    { runId: 'dup', story: 'staging', externalPending: 1, tools: [{ kind: 'recall_history', status: 'running' }] },
    { runId: 'dup', story: 'committed', externalReturned: 2, tools: [{ kind: 'memory_store', status: 'failed' }] },
    { runId: 'dup', story: 'rejected', externalPending: -1, externalReturned: 4, externalUnknown: 0 }
  ]
});
assert.equal(duplicate.runs.length, 1, 'same runId is one aggregated run');
assert.equal(duplicate.runs[0].index, 1);
assert.equal(duplicate.runs[0].story, 'staging', 'first whitelisted story wins');
assert.deepEqual(duplicate.runs[0].tools, [
  { index: 1, kind: 'recall_history', status: 'running' },
  { index: 2, kind: 'memory_store', status: 'failed' }
]);
assert.deepEqual(duplicate.runs[0].external, { pending: null, returned: 6, unknown: 0 }, 'corrupt entry nulls only that counter');
assert.deepEqual(duplicate.runs[0].usage, { input: 15, read: 3, write: 4, output: 5 });
assert.deepEqual(duplicate.runs[0].attempts, { success: 1, error: 1, cancelled: 0, pending: 0, unknown: 0 });

const manyRuns = Array.from({ length: 120 }, (_, i) => ({
  runId: 'RUN_SECRET-' + i,
  story: 'committed',
  tools: [{ kind: 'card_lore', status: 'returned' }]
}));
const manyTools = Array.from({ length: 130 }, () => ({ kind: 'update_vars', status: 'returned' }));
manyRuns[0].tools = manyTools;
manyRuns[0].truncated = false;
manyRuns[1].truncated = true;
const capped = activityReport({
  attempts: [{ runId: 'RUN_SECRET-0', status: 'success', input: 1, read: 0, write: 0, output: 1 }],
  activity: manyRuns
});
assert.equal(capped.runs.length, 100, 'at most 100 runs kept');
assert.equal(capped.truncated.runs, true);
assert.equal(capped.truncated.tools, true);
assert.equal(capped.runs[0].tools.length, 100, 'at most 100 tools per run');
assert.equal(capped.runs[0].toolsTruncated, true);
assert.equal(capped.runs[1].toolsTruncated, true, 'source truncated flag is preserved');
assert.equal(capped.runs[2].toolsTruncated, false);
assert.equal(capped.runs[0].tools[0].index, 1);
assert.equal(capped.runs[0].tools[99].index, 100);
const cappedBlob = JSON.stringify(capped);
assert.equal(cappedBlob.includes('RUN_SECRET'), false, 'capped runs stay anonymous');
assert.equal(cappedBlob.includes('card_lore'), true, 'only allowlisted kind tokens appear');

// 5. Huge numeric values never overflow into an unverified total.
const big = activityReport({
  attempts: [
    { runId: 'big', status: 'success', input: Number.MAX_SAFE_INTEGER, read: 0, write: 0, output: 0 },
    { runId: 'big', status: 'success', input: 2, read: 0, write: 0, output: 0 }
  ],
  activity: [
    { runId: 'big', story: 'committed', externalPending: Number.MAX_SAFE_INTEGER },
    { runId: 'big', story: 'committed', externalPending: 2, externalReturned: 2 }
  ]
});
assert.deepEqual(big.runs[0].usage, { input: null, read: 0, write: 0, output: 0 }, 'unsafe sum is null');
assert.equal(big.runs[0].external.pending, null, 'unsafe external sum is null');
assert.equal(big.runs[0].external.returned, 2);
assert.equal(JSON.stringify(big).includes('NaN'), false);
assert.equal(capped.runs.length + report.runs.length + mixed.runs.length + proto.runs.length > 0, true);
console.log('PASS activity report: aggregation, whitelist redaction, malformed inputs, prototype keys and caps');
