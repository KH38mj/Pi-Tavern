// Directed contract tests for the W4 activity strip in the memory usage ledger.
// Runs with `node scripts/test-activity-view.mjs`; imports the shipped ES module.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';

const staticDir = path.resolve(import.meta.dirname, '..', 'internal/webui/static');
const view = await import(pathToFileURL(path.join(staticDir, 'activity-view.js')).href);

assert.equal(view.activityKindLabel('card_lore'), '世界书检索');
assert.equal(view.activityKindLabel('recall_history'), '历史召回');
assert.equal(view.activityKindLabel('memory_store'), '记忆归档');
assert.equal(view.activityKindLabel('update_vars'), '变量更新');
assert.equal(view.activityKindLabel('other'), '其它本地工具');
for (const raw of ['mcp__secret_tool', 'shell_exec', 'EXTERNAL_SECRET', '']) {
  assert.equal(view.activityKindLabel(raw), '其它本地工具', 'unknown kind never echoes raw name');
}
assert.equal(view.activityStoryLabel('staging'), '待提交');
assert.equal(view.activityStoryLabel('committed'), '已提交');
assert.equal(view.activityStoryLabel('rejected'), '已拒绝');
assert.equal(view.activityStoryLabel('revoked'), '已撤销');
assert.equal(view.activityStoryLabel('FORGED_STORY'), '状态未知');
assert.equal(view.activityToolStatusLabel('running'), '进行中');
assert.equal(view.activityToolStatusLabel('returned'), '已返回');
assert.equal(view.activityToolStatusLabel('failed'), '失败');
assert.equal(view.activityToolStatusLabel('cancelled'), '已取消');
assert.equal(view.activityToolStatusLabel('denied'), '已拒绝');
assert.equal(view.activityToolStatusLabel('FORGED_STATUS'), '状态未知');
assert.equal(view.activityPermissionLabel('read'), '只读');
assert.equal(view.activityPermissionLabel('write'), '写入');
assert.equal(view.activityPermissionLabel('FORGED_PERM'), '写入');

const sentinels = ['EXTERNAL_SECRET', 'call-secret', 'RESULT_SENTINEL', 'C:\\Users\\secret', 'shell_exec', 'mcp__secret'];
const rawTools = Array.from({ length: 130 }, (_, i) => ({
  seq: i + 1,
  kind: i === 0 ? 'mcp__secret' : 'update_vars',
  permission: i === 1 ? 'FORGED_PERM' : 'write',
  status: i === 2 ? 'FORGED_STATUS' : 'returned',
  startedAt: 1700000000000 + i,
  endedAt: i === 2 ? 0 : 1700000000000 + i + 25,
  toolName: 'EXTERNAL_SECRET',
  callId: 'call-secret',
  args: { secret: 'RESULT_SENTINEL' },
  path: 'C:\\Users\\secret'
}));
const rawActivity = [{
  runId: 'run-1',
  story: 'committed',
  turnId: 7,
  candidateId: 'candA',
  startedAt: 1700000000000,
  endedAt: 1700000004000,
  tools: rawTools,
  truncated: true,
  toolName: 'EXTERNAL_SECRET',
  args: { secret: 'RESULT_SENTINEL' }
}, {
  runId: 'run-unbound',
  story: 'staging',
  turnId: 0,
  candidateId: '',
  startedAt: 1700000001000,
  endedAt: 0,
  tools: [{ seq: 1, kind: 'card_lore', permission: 'read', status: 'running', startedAt: 1700000001000, endedAt: 0 }],
  truncated: false
}, null, { runId: '   ' }, { runId: 'run-unknown', story: 'FORGED_STORY', tools: [{ seq: 0, kind: 'mcp__secret', status: 'running' }] }];
const normalized = view.normalizeActivityList(rawActivity);
assert.equal(normalized.length, 3, 'blank/malformed runs are dropped');
assert.equal(normalized[0].tools.length, 100, 'each run keeps at most 100 tools');
assert.equal(normalized[0].truncated, true);
assert.deepEqual(Object.keys(normalized[0]).sort(), ['candidateId', 'endedAt', 'runId', 'startedAt', 'story', 'tools', 'truncated', 'turnId']);
assert.deepEqual(Object.keys(normalized[0].tools[0]).sort(), ['endedAt', 'kind', 'permission', 'seq', 'startedAt', 'status']);
assert.equal(normalized[0].tools[0].kind, 'other', 'unknown tool kind maps to other');
assert.equal(normalized[0].tools[1].permission, 'write', 'unknown permission conservatively maps to write');
assert.equal(normalized[0].tools[2].status, '', 'unknown status is not echoed');
assert.equal(normalized[0].tools[5].status, 'returned');
const serialized = JSON.stringify(normalized);
for (const secret of sentinels) assert.equal(serialized.includes(secret), false, 'never echoes ' + secret);
assert.equal(normalized[1].turnId, 0);
assert.equal(normalized[1].candidateId, '');
assert.equal(normalized[1].endedAt, 0);
assert.equal(normalized[2].story, '', 'unknown story is not echoed');
assert.equal(serialized.includes('FORGED'), false);

assert.equal(view.formatActivityDuration(1000, 1250), '250 ms');
assert.equal(view.formatActivityDuration(1000, 3000), '2.0 s');
assert.equal(view.formatActivityDuration(1000, 66000), '1 分 5 秒');
assert.equal(view.formatActivityDuration(1000, 0), '耗时未知');
assert.equal(view.formatActivityDuration(0, 0), '耗时未知');
assert.equal(view.formatActivityDuration(5000, 4000), '耗时未知');
assert.equal(view.formatActivityCandidate(''), '未绑定候选');
assert.equal(view.formatActivityCandidate('candA'), 'candA');
assert.equal(view.formatActivityTurn(0), '未绑定楼层');
assert.equal(view.formatActivityTurn(7, [{id:5},{id:7}]), '第 2 楼');
assert.equal(view.formatActivityTurn(7, [{id:7,__pending:true}]), '原楼层不可用');

const attempts = [
  { runId: 'run-1', attempt: 1, purpose: 'main', protocol: 'chat', status: 'success', input: 10, output: 5, costUsd: 0.01, priceVersion: 'p1', createdAt: 1700000000500, recalls: [] },
  { runId: 'run-usage-only', attempt: 1, purpose: 'tool', protocol: 'chat', status: 'error', input: 2, output: 0, costUsd: 0.002, createdAt: 1700000002000, recalls: [] }
];
const events = [
  { runId: 'run-2', story: 'committed', turnId: 9, candidateId: 'candB', startedAt: 1700000003000, endedAt: 1700000005000, tools: [], truncated: false },
  { runId: 'run-1', story: 'rejected', turnId: 0, candidateId: '', startedAt: 1700000000000, endedAt: 1700000000400, tools: [], truncated: false }
];
const groups = view.mergeUsageAndActivity(attempts, events);
assert.deepEqual(groups.map(g => g.runId), ['run-1', 'run-usage-only', 'run-2'], 'usage groups keep order; activity-only run is appended');
assert.equal(groups[0].attempts.length, 1);
assert.equal(groups[0].activity.story, 'rejected');
assert.equal(groups[1].attempts.length, 1);
assert.equal(groups[1].activity, null);
assert.equal(groups[2].attempts.length, 0, 'activity-only run is never given a fake attempt');
assert.equal(groups[2].activity.story, 'committed');
const activityOnly = view.mergeUsageAndActivity([], events);
assert.equal(activityOnly.length, 2, 'runs without usage stay visible');
assert.deepEqual(activityOnly.map(g => g.runId), ['run-2', 'run-1'], 'API story.stage ordering is preserved');
assert.equal(activityOnly.every(g => g.attempts.length === 0), true, 'does not fabricate zero-cost usage');
assert.deepEqual(view.normalizeActivityList(undefined), []);
assert.deepEqual(view.normalizeActivityList({}), []);
assert.deepEqual(view.normalizeActivityList([]), []);

assert.equal(view.isStaleUsageResponse(1, 1, 's1', 's1'), false, 'current response is accepted');
assert.equal(view.isStaleUsageResponse(1, 2, 's1', 's1'), true, 'older sequence is stale');
assert.equal(view.isStaleUsageResponse(2, 2, 's2', 's1'), true, 'switched session response is stale');
assert.equal(view.isStaleUsageResponse(2, 2, null, 's1'), true, 'cleared session response is stale');

const viewSource = fs.readFileSync(path.join(staticDir, 'activity-view.js'), 'utf8');
const appSource = fs.readFileSync(path.join(staticDir, 'app.js'), 'utf8');
const cssSource = fs.readFileSync(path.join(staticDir, 'styles.css'), 'utf8');
assert.equal(/innerHTML|outerHTML|insertAdjacentHTML/.test(viewSource), false, 'activity view builds text only');
assert.equal((appSource.match(/innerHTML/g) || []).length, 1, 'no new innerHTML added to app.js');
assert.match(appSource, /from '\.\/activity-view\.js'/);
assert.match(appSource, /normalizeActivityList\(res\?\.activity\)/);
assert.match(appSource, /mergeUsageAndActivity\(usageAttempts, usageActivity\)/);
assert.match(appSource, /isStaleUsageResponse\(/);
assert.match(cssSource, /\.mem-activity-story/);
assert.match(cssSource, /\.mem-activity-tool/);
assert.match(cssSource, /\.mem-activity-candidate/);
console.log('PASS activity view: labels, whitelist redaction, duration, merge, stale response and static hygiene');
const [external] = view.normalizeActivityList([{runId:'e', externalPending: -1, externalReturned: 2, externalUnknown: 1, rawCall: 'secret'}]);
assert.equal(external.externalReturned, 2);
assert.equal(external.externalUnknown, 1);
assert.ok(!('rawCall' in external || 'externalPending' in external));
