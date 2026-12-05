// This compatibility boundary deliberately targets one installed SDK/CLI pair.
// Unknown getter contents are never copied into bridge output or errors.
export const nativeHighProfile = 'claude-sdk@0.3.332/cli-2.1.332/sonnet46-native-high-v1';
export const nativeHighModel = 'claude-sonnet-4-6';
class NativeEffortIntegrityError extends Error {}
export const nativeEffortIntegrityError = () => new NativeEffortIntegrityError('Native effort control integrity failed');
export const isNativeEffortIntegrityError = error => error instanceof NativeEffortIntegrityError;
const fail = () => { throw nativeEffortIntegrityError(); };
export function nativeEffortControl(expected, requestedSession = '') {
  if (!expected || Object.keys(expected).length !== 3 || expected.profile !== nativeHighProfile || expected.model !== nativeHighModel || expected.requested !== 'high') fail();
  let state = 'expected', session = requestedSession, failure;
  let endLifetime;
  const lifetime = new Promise(resolve => { endLifetime = resolve; });
  if (typeof session !== 'string' || session.length > 256) fail();
  const observeSession = value => {
    if (typeof value !== 'string' || !value || value.length > 256 || session && session !== value) fail();
    session = value;
  };
  const observation = () => ({ profile: nativeHighProfile, model: nativeHighModel, requested: 'high', applied: 'high' });
  return {
    async prepare(query, timeout = 2000) {
      if (state !== 'expected' || typeof query?.initializationResult !== 'function' || typeof query?.getSettings !== 'function') fail();
      state = 'preparing';
      let timer;
      try {
        await Promise.race([lifetime.then(error => { throw error; }), (async () => {
          const init = await query.initializationResult();
          if (init?.claude_code_version !== '2.1.332' || init.hooks_applied !== true || init.hook_on_failure_supported !== true || !Array.isArray(init.models) || init.models.length > 256) fail();
          const rows = init.models.filter(row => row?.value === nativeHighModel);
          const row = rows[0];
          if (rows.length !== 1 || row.resolvedModel !== nativeHighModel || row.supportsEffort !== true || !Array.isArray(row.supportedEffortLevels) || row.supportedEffortLevels.length > 8 || row.supportedEffortLevels.some(x => typeof x !== 'string' || x.length > 16) || !row.supportedEffortLevels.includes('high')) fail();
          const settings = await query.getSettings();
          if (!settings || typeof settings !== 'object' || Array.isArray(settings) || !settings.applied || typeof settings.applied !== 'object' || Array.isArray(settings.applied) || settings.applied.model !== nativeHighModel || settings.applied.effort !== 'high') fail();
        })(), new Promise((_, reject) => { timer = setTimeout(() => reject(nativeEffortIntegrityError()), Math.min(2000, Math.max(1, timeout))); })]);
        if (state !== 'preparing') throw failure ?? nativeEffortIntegrityError();
        state = 'ready'; return observation();
      } catch (error) { state = 'failed'; throw isNativeEffortIntegrityError(error) || nativeEffortAuthenticationFailure(error) ? error : failure ?? error; } finally { clearTimeout(timer); }
    },
    bind(frame) {
      if (frame.profile !== nativeHighProfile || frame.model !== nativeHighModel || frame.applied !== 'high' || Object.keys(frame).some(k => !['version', 'type', 'profile', 'model', 'applied'].includes(k))) fail();
      if (state !== 'ready') { if (failure) throw failure; fail(); }
      state = 'bound';
    },
    observeSession,
    permission() { if (state !== 'bound') { if (failure) throw failure; fail(); } if (!session) fail(); },
    hook(input, stop = false) {
      if (input?.agent_id || input?.effort?.level !== 'high') fail();
      observeSession(input?.session_id);
      if (state !== 'bound') { if (failure) throw failure; fail(); }
      if (stop) state = 'stopped';
      return observation();
    },
    complete() { if (state !== 'stopped' || !session) fail(); },
    invalidate(error = nativeEffortIntegrityError()) {
      if (!failure || isNativeEffortIntegrityError(error)) failure = error;
      state = 'failed'; endLifetime(failure);
    },
  };
}

// Only trusted SDK exception/envelope metadata is inspected. Neither model text
// nor structured task output enters this bounded fixed-diagnosis classifier.
export function nativeEffortAuthenticationFailure(source) {
  const codes = ['authentication_failed', 'oauth_org_not_allowed', 'cloud_credential_error'];
  if (codes.includes(source?.error) || codes.includes(source?.code) || source?.status === 401 || source?.status === 403) return true;
  const strings = [source?.message, ...(Array.isArray(source?.errors) ? source.errors.slice(0, 16) : [])];
  let bytes = 0, count = 0;
  for (const value of strings) {
    if (typeof value !== 'string' || count++ >= 16) continue;
    const remaining = 4096 - bytes;
    if (remaining <= 0) break;
    const text = Buffer.from(value.slice(0, remaining)).subarray(0, remaining).toString('utf8').toLowerCase();
    bytes += Buffer.byteLength(text);
    if (/401|403|authentication|credential|oauth|forbidden|authorization|permission denied|access denied|unauthorized/.test(text)) return true;
  }
  return false;
}
