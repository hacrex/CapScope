'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const source = fs.readFileSync('internal/web/static/recorder.js', 'utf8');
const {timeline} = vm.runInNewContext(source + '\nCapScopeRecorder');
const snapshot = {ts:1000, kind:'crash', container:'shop', exit_code:42};

test('order evidence by timestamp and preserve event order at sub-millisecond resolution', () => {
  const rows = timeline({
    from_ms:500, to_ms:1200,
    snapshot:{...snapshot, deploy:{ts:500,version:'v2'}, logs:[
      {ts:990, stream:'e', line:'final marker'}, {ts:480, line:'old marker'}
    ], metrics:[{ts:950, mem:1024}]},
    events:[
      {ts:999, action:'kill', signal:9}, {ts:999, action:'stop'},
      {ts:1000, action:'die', exit_code:42}, {ts:1200, action:'destroy'},
      {ts:1201, action:'start'}
    ]
  });
  assert.deepEqual(Array.from(rows, r => r.label), ['Deploy','Sample','stderr','kill','stop','die','destroy']);
  assert.equal(rows.filter(r => r.incident).length,1);
  assert.equal(rows.find(r => r.incident).text,'Exit 42');
  assert.equal(rows[3].text,'Signal 9');
});

test('a health snapshot cannot be attributed to a nearby death', () => {
  const rows = timeline({from_ms:0,to_ms:2000,snapshot:{...snapshot,kind:'unhealthy'},
    events:[{ts:1000,action:'die',exit_code:42}]});
  assert.equal(rows.length,2);
  assert.equal(rows.find(r => r.incident).label,'Snapshot');
});

test('missing legacy arrays and a deploy after the incident do not invent evidence', () => {
  const rows = timeline({from_ms:0,to_ms:2000,snapshot:{...snapshot,deploy:{ts:1500,version:'v3'}}});
  assert.equal(rows.length,1);
  assert.equal(rows[0].incident,true);
  assert.equal(rows[0].ts,1000);
});

test('an exit with another code remains distinct from the incident', () => {
  const rows = timeline({from_ms:0,to_ms:2000,snapshot,events:[{ts:1000,action:'die',exit_code:0}]});
  assert.equal(rows.length,2);
  assert.equal(rows[0].text,'Exit 0');
  assert.equal(rows[1].incident,true);
});

test('merged Kubernetes logs keep their stream identity', () => {
  const rows = timeline({from_ms:0,to_ms:2000,snapshot:{...snapshot,logs:[
    {ts:990,stream:'combined',line:'previous execution'}
  ]}});
  assert.equal(rows[0].label,'combined');
});
