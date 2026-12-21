import { execFile } from 'node:child_process';
import { promisify } from 'node:util';
import { GrpcError, grpcStatus } from '@chaitin-ai/octobus-sdk';

const execFileAsync = promisify(execFile);
const PREFIX = 'partner.data_refresh.v1.PartnerDataRefresh';

export const METHODS = {
  RUN_PARTNER_HEALTH_REFRESH: `${PREFIX}/RunPartnerHealthRefresh`,
  RUN_PLAZA_KNOWLEDGE_SYNC: `${PREFIX}/RunPlazaKnowledgeSync`,
};

// Fixed host scripts. Requests never carry paths, scripts or commands.
export const FIXED_SCRIPTS = {
  partnerHealth: '/Users/shujianda/Desktop/OH-WorkSpace/octobus/scripts/openclaw-migration/refresh_partner_health.py',
  plazaKnowledge: '/Users/shujianda/Desktop/OH-WorkSpace/octobus/scripts/openclaw-migration/refresh_plaza_knowledge.py',
};

const asString = (value) => String(value ?? '').trim();
const asInt = (value) => (Number.isFinite(Number(value)) ? Math.trunc(Number(value)) : 0);
const unavailable = (message) => new GrpcError(grpcStatus.UNAVAILABLE, `UNAVAILABLE: ${message}`);

export const resolveConfig = (config = {}) => ({
  pythonPath: asString(config.pythonPath) || '/usr/bin/python3',
  timeoutMs:
    Number.isInteger(Number(config.timeoutMs)) && Number(config.timeoutMs) >= 1000
      ? Number(config.timeoutMs)
      : 900000,
});

export const parseSummary = (stdout) => {
  const text = asString(stdout);
  try {
    const payload = JSON.parse(text);
    if (payload && typeof payload === 'object' && !Array.isArray(payload)) return payload;
  } catch {
    // fall through to the explicit error below
  }
  throw unavailable('refresh script returned no structured summary');
};

const runScript = async ({ scriptPath, args, config, execImpl }) => {
  const resolved = resolveConfig(config);
  try {
    const { stdout } = await execImpl(resolved.pythonPath, [scriptPath, ...args], {
      timeout: resolved.timeoutMs,
      maxBuffer: 16 * 1024 * 1024,
      encoding: 'utf8',
      windowsHide: true,
    });
    return { summary: parseSummary(stdout), exitCode: 0 };
  } catch (error) {
    if (error instanceof GrpcError) throw error;
    if (error?.stdout) {
      try {
        return { summary: parseSummary(error.stdout), exitCode: Number.isInteger(error.code) ? error.code : 1 };
      } catch {
        // fall through to transport error
      }
    }
    if (error?.killed || error?.signal || error?.code === 'ETIMEDOUT') {
      throw unavailable('refresh script timed out');
    }
    throw unavailable('refresh script failed');
  }
};

const errorText = (summary, exitCode) =>
  asString(summary.error) || asString(summary.status) || `refresh script exited with ${exitCode}`;

export const runPartnerHealthRefresh = async ({ config = {}, request = {}, execImpl = execFileAsync } = {}) => {
  const dryRun = request?.dryRun === true;
  const args = ['refresh', '--json'];
  if (dryRun) args.push('--dry-run');
  const { summary, exitCode } = await runScript({
    scriptPath: FIXED_SCRIPTS.partnerHealth,
    args,
    config,
    execImpl,
  });
  const status = asString(summary.status) || (summary.ok === true ? 'ok' : 'failed');
  return {
    status,
    dryRun,
    changed: summary.changed === true,
    dataDate: asString(summary.dataDate),
    batchId: asString(summary.batchId),
    csvSha256: asString(summary.csvSha256),
    levelProgressStatus: asString(summary.levelProgress?.status),
    levelProgressReason: asString(summary.levelProgress?.reason),
    durationMs: asInt(summary.durationMs),
    error: summary.ok === true && status !== 'blocked' ? '' : errorText(summary, exitCode),
  };
};

export const runPlazaKnowledgeSync = async ({ config = {}, request = {}, execImpl = execFileAsync } = {}) => {
  const dryRun = request?.dryRun === true;
  const args = ['sync', '--json'];
  if (dryRun) args.push('--dry-run');
  const { summary, exitCode } = await runScript({
    scriptPath: FIXED_SCRIPTS.plazaKnowledge,
    args,
    config,
    execImpl,
  });
  const status = asString(summary.status) || (summary.ok === true ? 'ok' : 'failed');
  const okStatuses = new Set(['ok', 'noop', 'repaired', 'update_available']);
  return {
    status,
    dryRun,
    changed: summary.changed === true,
    changedFiles: asInt(summary.changedFiles ?? (Array.isArray(summary.files) ? summary.files.length : 0)),
    upstreamChanged: summary.upstreamChanged === true,
    mirrorConsistent: summary.mirrorConsistent === true,
    upstreamBundleSha256: asString(summary.upstreamBundleSha256),
    durationMs: asInt(summary.durationMs),
    error: summary.ok === true && okStatuses.has(status) ? '' : errorText(summary, exitCode),
  };
};

export const handlers = {
  [METHODS.RUN_PARTNER_HEALTH_REFRESH]: async (ctx = {}) =>
    runPartnerHealthRefresh({ config: ctx.config ?? {}, request: ctx.request ?? ctx.req ?? {} }),
  [METHODS.RUN_PLAZA_KNOWLEDGE_SYNC]: async (ctx = {}) =>
    runPlazaKnowledgeSync({ config: ctx.config ?? {}, request: ctx.request ?? ctx.req ?? {} }),
};

export const _test = { parseSummary, resolveConfig, runPartnerHealthRefresh, runPlazaKnowledgeSync };
