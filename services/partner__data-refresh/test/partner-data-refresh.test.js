import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { GrpcError, grpcStatus } from '@chaitin-ai/octobus-sdk';
import { _test, FIXED_SCRIPTS, handlers, METHODS } from '../src/partner-data-refresh.js';
import { service } from '../src/service.js';

const here = path.dirname(fileURLToPath(import.meta.url));
const root = path.resolve(here, '..');

test('health refresh runs the fixed script with only a dry-run flag and parses evidence', async () => {
  let captured;
  const response = await _test.runPartnerHealthRefresh({
    config: { pythonPath: '/usr/bin/python3', timeoutMs: 120000 },
    request: { dryRun: true, scriptPath: '/tmp/evil.py', command: 'rm -rf /', args: ['--bad'] },
    execImpl: async (command, args, options) => {
      captured = { command, args, options };
      return {
        stdout: JSON.stringify({
          ok: true, status: 'update_available', dryRun: true, changed: false,
          dataDate: '2026-12-18', batchId: '2026年12月18日', csvSha256: 'a'.repeat(64),
          levelProgress: { status: 'blocked_missing_field', reason: 'no 签约日期' }, durationMs: 42,
        }),
      };
    },
  });
  assert.equal(captured.command, '/usr/bin/python3');
  assert.deepEqual(captured.args, [FIXED_SCRIPTS.partnerHealth, 'refresh', '--json', '--dry-run']);
  assert.equal(captured.args.some((item) => String(item).includes('evil')), false);
  assert.equal(captured.options.timeout, 120000);
  assert.equal(response.status, 'update_available');
  assert.equal(response.dryRun, true);
  assert.equal(response.changed, false);
  assert.equal(response.dataDate, '2026-12-18');
  assert.equal(response.levelProgressStatus, 'blocked_missing_field');
  assert.equal(response.error, '');
});

test('health guard block is returned as structured status, not as an opaque crash', async () => {
  const response = await _test.runPartnerHealthRefresh({
    execImpl: async () => {
      const error = new Error('exit 5');
      error.code = 5;
      error.stdout = JSON.stringify({
        ok: false, status: 'blocked',
        error: 'v23 total drop -21.91% exceeds 10.00%',
        dataDate: '2026-12-18', batchId: '2026年12月18日',
      });
      throw error;
    },
  });
  assert.equal(response.status, 'blocked');
  assert.equal(response.changed, false);
  assert.match(response.error, /v23 total drop/);
});

test('plaza sync runs the fixed script, forwards dryRun only, and returns freshness evidence', async () => {
  let captured;
  const response = await _test.runPlazaKnowledgeSync({
    config: { pythonPath: '/opt/python3', timeoutMs: 300000 },
    request: { dryRun: true, hostRoot: '/tmp/other', command: 'curl' },
    execImpl: async (command, args, options) => {
      captured = { command, args, options };
      return {
        stdout: JSON.stringify({
          ok: true, status: 'update_available', dryRun: true, changed: true,
          changedFiles: 18, upstreamChanged: true, mirrorConsistent: true,
          upstreamBundleSha256: 'b'.repeat(64), durationMs: 43000,
        }),
      };
    },
  });
  assert.equal(captured.command, '/opt/python3');
  assert.deepEqual(captured.args, [FIXED_SCRIPTS.plazaKnowledge, 'sync', '--json', '--dry-run']);
  assert.equal(captured.args.includes('/tmp/other'), false);
  assert.equal(response.status, 'update_available');
  assert.equal(response.changedFiles, 18);
  assert.equal(response.upstreamChanged, true);
  assert.equal(response.mirrorConsistent, true);
  assert.equal(response.error, '');
});

test('live runs omit --dry-run and structured failures keep their status', async () => {
  let capturedArgs;
  const blocked = await _test.runPlazaKnowledgeSync({
    execImpl: async (_command, args) => {
      capturedArgs = args;
      const error = new Error('exit 5');
      error.code = 5;
      error.stdout = JSON.stringify({ ok: false, status: 'failed', error: 'staged snapshot failed consistency verification' });
      throw error;
    },
  });
  assert.deepEqual(capturedArgs, [FIXED_SCRIPTS.plazaKnowledge, 'sync', '--json']);
  assert.equal(blocked.status, 'failed');
  assert.match(blocked.error, /consistency verification/);
});

test('transport errors and malformed output map to UNAVAILABLE', async () => {
  await assert.rejects(
    () => _test.runPartnerHealthRefresh({
      execImpl: async () => {
        const error = new Error('secret stderr');
        error.code = 'ETIMEDOUT';
        throw error;
      },
    }),
    (error) => error instanceof GrpcError && error.code === grpcStatus.UNAVAILABLE,
  );
  await assert.rejects(
    () => _test.runPlazaKnowledgeSync({
      execImpl: async () => ({ stdout: 'not json at all' }),
    }),
    (error) => error instanceof GrpcError && error.code === grpcStatus.UNAVAILABLE,
  );
  await assert.rejects(
    () => _test.runPlazaKnowledgeSync({
      execImpl: async () => {
        const error = new Error('boom');
        error.stderr = 'sensitive stderr';
        throw error;
      },
    }),
    (error) => error instanceof GrpcError && error.code === grpcStatus.UNAVAILABLE && !String(error.message).includes('sensitive'),
  );
});

test('handlers and service registry expose exactly the two narrow methods', async () => {
  assert.equal(typeof handlers[METHODS.RUN_PARTNER_HEALTH_REFRESH], 'function');
  assert.equal(typeof handlers[METHODS.RUN_PLAZA_KNOWLEDGE_SYNC], 'function');
  assert.equal(typeof service.handlers[METHODS.RUN_PARTNER_HEALTH_REFRESH], 'function');
  assert.equal(typeof service.handlers[METHODS.RUN_PLAZA_KNOWLEDGE_SYNC], 'function');
  assert.deepEqual(Object.keys(METHODS).sort(), ['RUN_PARTNER_HEALTH_REFRESH', 'RUN_PLAZA_KNOWLEDGE_SYNC']);
});

test('contract keeps request payloads to dryRun only and config free of path/command overrides', async () => {
  const proto = await readFile(path.join(root, 'proto/partner_data_refresh.proto'), 'utf8');
  const requestBlocks = [...proto.matchAll(/message (Run\w+Request) \{([\s\S]*?)\}/g)];
  assert.equal(requestBlocks.length, 2);
  for (const [, name, body] of requestBlocks) {
    const fields = body.split('\n').map((line) => line.trim()).filter((line) => line && !line.startsWith('//'));
    assert.deepEqual(fields, ['bool dry_run = 1 [json_name = "dryRun"];'], name);
  }
  const schema = JSON.parse(await readFile(path.join(root, 'config.schema.json'), 'utf8'));
  assert.deepEqual(Object.keys(schema.properties).sort(), ['pythonPath', 'timeoutMs']);
  assert.equal(schema.additionalProperties, false);
  const secretSchema = JSON.parse(await readFile(path.join(root, 'secret.schema.json'), 'utf8'));
  assert.deepEqual(secretSchema.properties, {});
});
