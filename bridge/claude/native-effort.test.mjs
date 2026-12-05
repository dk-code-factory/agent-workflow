import { test } from 'node:test';
import assert from 'node:assert/strict';
import { nativeEffortControl, nativeHighProfile, nativeHighModel, isNativeEffortIntegrityError, nativeEffortAuthenticationFailure } from './native-effort.mjs';
import { mkdtemp, readFile, writeFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { spawn } from 'node:child_process';
const expected = { profile: nativeHighProfile, model: nativeHighModel, requested: 'high' };
const initialization = () => ({ claude_code_version: '2.1.332', hooks_applied: true, hook_on_failure_supported: true, models: [{ value: nativeHighModel, resolvedModel: nativeHighModel, supportsEffort: true, supportedEffortLevels: ['low', 'medium', 'high', 'max'] }] });
const query = () => ({ initializationResult: async () => initialization(), getSettings: async () => ({ applied: { model: nativeHighModel, effort: 'high' } }) });
const ack = { version: 2, type: 'native_effort_bound', profile: nativeHighProfile, model: nativeHighModel, applied: 'high' };
const hook = { session_id: 'original', effort: { level: 'high' } };

test('high readback does not permit hooks before controller acknowledgement', async () => {
  const c = nativeEffortControl(expected, 'original');
  assert.throws(() => c.hook(hook));
  assert.deepEqual(await c.prepare(query()), { ...expected, applied: 'high' });
  assert.throws(() => c.hook(hook));
  c.bind(ack); c.hook(hook);
  assert.throws(() => c.complete());
  c.hook(hook, true); c.complete();
  assert.throws(() => c.hook(hook, true));
  assert.throws(() => c.bind(ack));
});

for (const variant of ['medium', 'low', 'null', 'missing', 'wrong-model', 'no-getter', 'bad-shape', 'wrong-cli', 'no-hooks', 'no-block', 'no-high', 'alias', 'duplicate-model', 'rejected-getter', 'timeout']) {
  test('refuse before prompt: ' + variant, async () => {
    const c = nativeEffortControl(expected, 'original'), q = query();
    const init = initialization();
    let applied = { model: nativeHighModel, effort: 'high' };
    if (['medium', 'low'].includes(variant)) applied.effort = variant;
    if (variant === 'null') applied.effort = null;
    if (variant === 'missing') delete applied.effort;
    if (variant === 'wrong-model') applied.model = 'other';
    q.getSettings = async () => ({ applied });
    if (variant === 'no-getter') delete q.getSettings;
    if (variant === 'bad-shape') q.getSettings = async () => [];
    if (variant === 'wrong-cli') init.claude_code_version = 'other';
    if (variant === 'no-hooks') init.hooks_applied = false;
    if (variant === 'no-block') init.hook_on_failure_supported = false;
    if (variant === 'no-high') init.models[0].supportedEffortLevels = ['low', 'medium'];
    if (variant === 'alias') init.models[0].resolvedModel = 'alias';
    if (variant === 'duplicate-model') init.models.push({ ...init.models[0] });
    if (variant === 'rejected-getter') q.getSettings = async () => { throw Error('RAW_SECRET_SETTINGS'); };
    if (variant === 'timeout') q.getSettings = () => new Promise(() => {});
    q.initializationResult = async () => init;
    await assert.rejects(c.prepare(q, 5), error => variant === 'rejected-getter' ? !isNativeEffortIntegrityError(error) : error.message === 'Native effort control integrity failed');
    assert.throws(() => c.bind(ack));
    assert.throws(() => c.hook(hook));
  });
}

for (const variant of ['medium', 'missing', 'foreign', 'child', 'invalidated']) {
  test('tool/Stop gate rejects changed control: ' + variant, async () => {
    const c = nativeEffortControl(expected, 'original'); await c.prepare(query()); c.bind(ack);
    const input = { ...hook };
    if (variant === 'medium') input.effort = { level: 'medium' };
    if (variant === 'missing') delete input.effort;
    if (variant === 'foreign') input.session_id = 'foreign';
    if (variant === 'child') input.agent_id = 'child';
    if (variant === 'invalidated') c.invalidate();
    assert.throws(() => c.hook(input, true));
  });
}


// The fixture parent reserves its bridge process group and acts as a Linux
// subreaper. Its watchdog/finally kills that group, then joins every descendant
// before acknowledging cleanup; no process search or discovered-PID killing.
const supervisor = String.raw`
import ctypes, errno, json, os, signal, subprocess, sys, time
if ctypes.CDLL(None, use_errno=True).prctl(36, 1, 0, 0, 0) != 0:
    raise OSError(ctypes.get_errno(), 'subreaper unavailable')
p = subprocess.Popen(sys.argv[1:3], start_new_session=True)
watchdog = False
reaped = 0
def terminate(signum, frame):
    raise InterruptedError('fixture parent cleanup')
signal.signal(signal.SIGTERM, terminate)
try:
    deadline = time.monotonic() + float(sys.argv[4])
    # Observe exit without reaping: the owned leader reserves the group ID
    # until group cleanup, so PID reuse cannot redirect a later signal.
    while os.waitid(os.P_PID, p.pid, os.WEXITED | os.WNOHANG | os.WNOWAIT) is None:
        if time.monotonic() >= deadline:
            watchdog = True
            break
        time.sleep(.005)
    code = 124 if watchdog else 0
except InterruptedError:
    code = 125
finally:
    signal.signal(signal.SIGTERM, signal.SIG_IGN)
    try: os.killpg(p.pid, signal.SIGKILL)
    except ProcessLookupError: pass
    status = p.wait(timeout=1)
    if not watchdog and code == 0: code = status
    deadline = time.monotonic() + 1
    joined = False
    while time.monotonic() < deadline:
        try:
            pid, status = os.waitpid(-1, os.WNOHANG)
            if pid: reaped += 1
            else: time.sleep(.005)
        except ChildProcessError:
            joined = True
            break
    try:
        os.killpg(p.pid, 0)
        empty = False
    except ProcessLookupError:
        empty = True
    with open(sys.argv[3], 'w') as f:
        json.dump(dict(watchdog=watchdog, joined=joined, group_empty=empty, descendants_reaped=reaped), f)
    if not joined or not empty: code = 126
sys.exit(code)
`;

// The maintained bridge runs with a substituted module, never the installed SDK.
for (const variant of ['high', 'formatter', 'medium', 'bad-tool', 'bad-stop', 'no-stop', 'retry', 'provider-failed', 'resumed-session', 'fresh-drift', 'watchdog', 'sdk-error', 'interrupt', 'resumed-hook', 'api-rate_limit', 'api-overloaded', 'api-server_error', 'api-authentication_failed', 'api-oauth_org_not_allowed', 'api-cloud_credential_error', 'auth-terminal', 'auth-exception', 'auth-status', 'init-interrupt', 'settings-interrupt', 'ack-interrupt', 'ack-disconnect', 'ack-model', 'ack-medium', 'ack-extra', 'ack-early', 'ack-duplicate', 'control-interrupt', 'control-auth', 'ack-late-cancel', 'second-spawn']) {
  test('bridge mock protocol preserves authority and gates original prompt: ' + variant, async t => {
    if (process.platform !== 'linux') return t.skip('fixture requires Linux subreaper ownership');
    const dir = await mkdtemp(join(tmpdir(), 'native-effort-'));
    let child, completion;
    try {
      for (const name of ['broker-stream.mjs', 'isolation.mjs', 'native-effort.mjs']) await writeFile(join(dir, name), await readFile(new URL(name, import.meta.url)));
      let source = await readFile(new URL('bridge.mjs', import.meta.url), 'utf8');
      source = source.replace("from '@anthropic-ai/claude-agent-sdk'", "from './sdk.mjs'").replace("import { z } from 'zod';", 'const z = {};').replace(/^const sdkMetadata = .*$/m, 'const sdkMetadata = {version: sdkVersion};');
      await writeFile(join(dir, 'bridge.mjs'), source);
      await writeFile(join(dir, 'sdk.mjs'), `
        import { writeFileSync } from 'node:fs';
        export const tool=()=>{}; export const createSdkMcpServer=()=>{};
        export function query({prompt,options}) {
          if(options.effort!=='high'||JSON.stringify(options.tools)!=='["Read"]'||options.permissionMode!=='default'||options.maxTurns!==undefined||options.agents&&Object.keys(options.agents).length) throw Error('authority/options changed');
          let owned, cancel, closeReject, processedInterrupt, controlObserved = false;
          const variant=${JSON.stringify(variant)};
          if(!['high','formatter','provider-failed'].includes(${JSON.stringify(variant)})) {
            owned=options.spawnClaudeCodeProcess({command:process.execPath,args:['-e','setInterval(()=>{},1000)'],cwd:${JSON.stringify(dir)},env:{PATH:process.env.PATH}});
            owned.once('exit',(code,signal)=>writeFileSync(${JSON.stringify(join(dir, 'owned-exit'))},JSON.stringify({code,signal})));
          }
          return {
            initializationResult:async()=>{ if(variant==='init-interrupt') {process.stdout.write(JSON.stringify({version:2,type:'progress',data:{type:'mock_init_pending'}})+'\\n');return new Promise((resolve,reject)=>{closeReject=reject;});} return (${JSON.stringify(initialization())}); },
            getSettings:async()=>{if(variant==='settings-interrupt') {process.stdout.write(JSON.stringify({version:2,type:'progress',data:{type:'mock_settings_pending'}})+'\\n');return new Promise((resolve,reject)=>{closeReject=reject;});}return ({applied:{model:${JSON.stringify(nativeHighModel)},effort:${JSON.stringify(variant === 'medium' ? 'medium' : 'high')}}});},
            close(){closeReject?.(Error('RAW_SECRET_SETTINGS pending control rejected'));if(owned&&!owned.killed)owned.kill('SIGTERM');writeFileSync(${JSON.stringify(join(dir, 'closed'))},'yes');}, interrupt:async()=>{
              if(variant==='control-interrupt') {writeFileSync(${JSON.stringify(join(dir,'interrupt-processed'))},JSON.stringify({afterControl:controlObserved}));processedInterrupt?.();}
              else cancel?.(Error('interrupted'));
            },
            async *[Symbol.asyncIterator]() {
              const row=await prompt[Symbol.asyncIterator]().next();
              if(row.done) return;
              writeFileSync(${JSON.stringify(join(dir, 'prompted'))},'yes');
              if(${JSON.stringify(variant)}==='resumed-hook') { await options.hooks.PreToolUse[0].hooks[0]({session_id:'replacement',effort:{level:'high'},tool_name:'Read',tool_use_id:'effect',tool_input:{}}); writeFileSync(${JSON.stringify(join(dir, 'effect'))},'unsafe'); }
              yield {type:'system',subtype:'init',session_id:${JSON.stringify(variant === 'resumed-session' ? 'replacement' : 'original')},tools:['Read'],plugins:[],skills:[]};
              if(${JSON.stringify(variant)}==='resumed-session'||${JSON.stringify(variant)}==='fresh-drift') {
                await options.hooks.PreToolUse[0].hooks[0]({session_id:'replacement',effort:{level:'high'},tool_name:'Read',tool_use_id:'effect',tool_input:{}});
                writeFileSync(${JSON.stringify(join(dir, 'effect'))},'unsafe');
              }
              if(${JSON.stringify(variant)}==='interrupt') await new Promise((resolve,reject)=>{cancel=reject;});
              if(${JSON.stringify(variant)}==='watchdog') await new Promise(()=>{});
              if(variant.startsWith('api-')) {yield {type:'assistant',session_id:'original',error:variant.slice(4),message:{content:[{type:'text',text:'RAW_SECRET_SETTINGS'}]}};return;}
              if(variant==='auth-exception') throw Error('403 forbidden RAW_SECRET_SETTINGS');
              if(variant==='auth-status') throw Object.assign(Error('RAW_SECRET_SETTINGS'),{status:401});
              if(variant==='control-auth') {try{await options.hooks.PreToolUse[0].hooks[0]({session_id:'original',effort:{level:'medium'},tool_name:'Read'});}catch{} throw Error('authentication failed RAW_SECRET_SETTINGS');}
              if(variant==='second-spawn') {
                const replacement=options.spawnClaudeCodeProcess({command:process.execPath,args:['-e',${JSON.stringify("require('node:fs').writeFileSync("+JSON.stringify(join(dir,'replacement-effect'))+",'unsafe');setInterval(()=>{},1000)")}],cwd:${JSON.stringify(dir)},env:{PATH:process.env.PATH}});
                writeFileSync(${JSON.stringify(join(dir,'replacement-returned'))},String(replacement.pid));
              }
              if(variant==='control-interrupt') {
                try {await options.hooks.PreToolUse[0].hooks[0]({session_id:'original',effort:{level:'medium'},tool_name:'Read'});}
                catch {controlObserved=true;}
                if(!controlObserved) throw Error('fixture control failure not observed');
                writeFileSync(${JSON.stringify(join(dir,'control-observed'))},'yes');
                let timer;
                try {
                  const interrupted=new Promise((resolve,reject)=>{processedInterrupt=resolve;timer=setTimeout(()=>reject(Error('fixture interruption not processed')),500);});
                  process.stdout.write(JSON.stringify({version:2,type:'progress',data:{type:'mock_control_failed'}})+'\\n');
                  await interrupted;
                  await new Promise(resolve=>setImmediate(resolve));
                } finally {clearTimeout(timer);}
                // Do not rethrow the typed hook error: the bridge must retain
                // its independent cause through this ordinary interruption.
                throw Error('interrupted');
              }
              if(${JSON.stringify(variant)}==='sdk-error') throw Error('RAW_SECRET_SETTINGS');
              if(${JSON.stringify(variant)}==='retry') {yield {type:'system',subtype:'api_retry',session_id:'original',raw:'RAW_SECRET_SETTINGS'};return;}
              if(${JSON.stringify(variant)}==='bad-tool') await options.hooks.PreToolUse[0].hooks[0]({session_id:'original',effort:{level:'medium'},tool_name:'Read'});
              if(${JSON.stringify(variant)}!=='no-stop') {
                const stop=await options.hooks.Stop[0].hooks[0]({session_id:'original',effort:{level:${JSON.stringify(variant === 'bad-stop' ? 'medium' : 'high')}},last_assistant_message:'{"verdict":"yes"}'});
                if(${JSON.stringify(variant)}==='formatter'&&stop.continue!==false) throw Error('formatter behavior changed');
              }
              yield {type:'result',session_id:'original',subtype:${JSON.stringify(['provider-failed','auth-terminal'].includes(variant) ? 'error_during_execution' : 'success')},errors:[variant==='auth-terminal'?'authentication failed RAW_SECRET_SETTINGS':'RAW_SECRET_SETTINGS'],result:'original response',usage:{input_tokens:1,output_tokens:1,cache_read_input_tokens:0,cache_creation_input_tokens:0},total_cost_usd:0.0123};
            }
          };
        }
      `);
      child = spawn('/usr/bin/python3', ['-c', supervisor, process.execPath, join(dir, 'bridge.mjs'), join(dir, 'cleanup'), variant === 'watchdog' ? '0.7' : '3'], { stdio: ['pipe', 'pipe', 'pipe'], env: { PATH: process.env.PATH } });
      let stdout = '', stderr = '', buffer = '';
      let ready = false, stopped = false;
      child.stdout.on('data', data => {
        stdout += data; buffer += data;
        while (buffer.includes('\n')) {
          const n = buffer.indexOf('\n'), frame = JSON.parse(buffer.slice(0, n)); buffer = buffer.slice(n + 1);
          if (frame.type === 'native_effort_ready') {
            ready = true;
            if (variant === 'ack-disconnect') child.stdin.end();
            else if (['ack-interrupt','ack-late-cancel'].includes(variant)) child.stdin.write(JSON.stringify({version:2,type:'interrupt'})+'\n'+(variant==='ack-late-cancel'?JSON.stringify(ack)+'\n':''));
            else {
              const response = {...ack};
              if (variant==='ack-model') response.model='wrong';
              if (variant==='ack-medium') response.applied='medium';
              if (variant==='ack-extra') response.raw='RAW_SECRET_SETTINGS';
              child.stdin.write(JSON.stringify(response)+'\n'+(variant==='ack-duplicate'?JSON.stringify(response)+'\n':''));
            }
          }
          if (frame.type === 'progress' && ['mock_init_pending','mock_settings_pending'].includes(frame.data?.type)) child.stdin.write(JSON.stringify({version:2,type:'interrupt'})+'\n');
          if (variant === 'control-interrupt' && frame.type==='progress' && frame.data?.type==='mock_control_failed') child.stdin.write(JSON.stringify({version:2,type:'interrupt'})+'\n');
          if (variant === 'interrupt' && frame.type === 'session') child.stdin.write(JSON.stringify({version:2,type:'interrupt'})+'\n');
          if (frame.type === 'native_effort_stop') stopped = true;
          if (frame.type === 'result') child.stdin.end();
        }
      });
      child.stderr.on('data', data => { stderr += data; });
      completion = new Promise((resolve, reject) => { child.once('error', reject); child.once('close', (code, signal) => resolve({ code, signal })); });
      child.stdin.on('error', error => { if(error.code!=='EPIPE') throw error; });
      child.stdin.write(JSON.stringify({ version: 2, type: 'turn_start', native_effort: expected, model: nativeHighModel, tools: ['Read'], prompt: 'original', ...(['resumed-session','resumed-hook'].includes(variant) ? {session_id:'original'} : {}), ...(variant === 'formatter' ? { schema: { type: 'object' } } : {}) }) + '\n'+(variant==='ack-early'?JSON.stringify(ack)+'\n':''));
      const ended = await completion;
      const cleanup = JSON.parse(await readFile(join(dir, 'cleanup'), 'utf8'));
      assert.equal(cleanup.joined, true); assert.equal(cleanup.group_empty, true);
      if (variant === 'watchdog') {
        assert.equal(ended.code, 124); assert.equal(cleanup.watchdog, true); assert.ok(cleanup.descendants_reaped >= 1);
        assert.ok(!stdout.includes('native_request')); return;
      }
      assert.equal(ended.signal, null, stdout + stderr);
      assert.equal(stderr, '');
      const frames = stdout.trim().split('\n').map(JSON.parse), result = frames.find(x => x.type === 'result');
      const succeeds = ['high', 'formatter'].includes(variant);
      const auth = variant.startsWith('api-authentication') || variant.startsWith('api-oauth') || variant.startsWith('api-cloud') || variant.startsWith('auth-');
      const canceled = ['init-interrupt','settings-interrupt','ack-interrupt','ack-disconnect','ack-late-cancel'].includes(variant);
      const beforePrompt = variant.startsWith('ack-') || ['medium','init-interrupt','settings-interrupt'].includes(variant);
      assert.equal(result?.status, succeeds ? 'succeeded' : 'failed', stdout);
      assert.equal(ready, !['medium','init-interrupt','settings-interrupt','ack-early'].includes(variant));
      assert.equal(stopped, succeeds || ['provider-failed','auth-terminal'].includes(variant));
      assert.ok(!frames.some(x => x.type === 'native_request'), stdout);
      await assert.rejects(readFile(join(dir, 'effect')));
      if(variant==='second-spawn') {await assert.rejects(readFile(join(dir,'replacement-returned')));await assert.rejects(readFile(join(dir,'replacement-effect')));}
      if(variant==='control-interrupt') {
        assert.equal(await readFile(join(dir,'control-observed'),'utf8'),'yes');
        assert.deepEqual(JSON.parse(await readFile(join(dir,'interrupt-processed'),'utf8')),{afterControl:true});
        assert.ok(frames.some(x=>x.type==='interrupted'),'bridge did not process interruption');
      }
      if (variant === 'no-stop') {
        const accounting = frames.find(x => x.type === 'native_effort_terminal');
        assert.equal(accounting.data.cost_usd, 0.0123); assert.equal(accounting.data.usage.input_tokens, 1);
        assert.equal(result.outputs.cost_usd, 0.0123);
      }
      if (beforePrompt) await assert.rejects(readFile(join(dir, 'prompted')));
      if (auth) { assert.equal(result.error_class,'authentication'); assert.equal(result.error,'Native effort original authentication failed'); }
      else if (canceled || variant.startsWith('api-') || ['provider-failed', 'sdk-error', 'interrupt'].includes(variant)) {
        assert.equal(result.error, 'Native effort original turn failed'); assert.equal(result.error_class, undefined);
      }
      else if (!succeeds) {
        assert.equal(result.error, variant==='control-auth'?'Native effort control integrity failed; authentication failed':'Native effort control integrity failed');
        assert.equal(result.error_class, 'action_integrity');
        if(variant!=='ack-early') assert.equal(JSON.parse(await readFile(join(dir, 'owned-exit'), 'utf8')).signal, 'SIGKILL');
      }
      assert.equal(frames.filter(x=>x.type==='result').length,1);
      assert.ok(!stdout.includes('RAW_SECRET_SETTINGS'));
      assert.equal(cleanup.watchdog,false);
      if(canceled) {assert.equal(JSON.parse(await readFile(join(dir,'owned-exit'),'utf8')).signal,'SIGKILL');await assert.rejects(readFile(join(dir,'prompted')));}
      if (variant === 'formatter') assert.equal(result.outputs.text, '{"verdict":"yes"}');
      if (['control-interrupt','second-spawn'].includes(variant)) t.diagnostic(JSON.stringify({fixture:variant,control_failure:result.error_class,interrupt_processed_after_control:variant==='control-interrupt'?JSON.parse(await readFile(join(dir,'interrupt-processed'),'utf8')).afterControl:undefined,interrupted_frame:frames.some(x=>x.type==='interrupted'),native_requests:frames.filter(x=>x.type==='native_request').length,owned_exit:JSON.parse(await readFile(join(dir,'owned-exit'),'utf8')),watchdog:cleanup.watchdog,joined:cleanup.joined,group_empty:cleanup.group_empty}));
    } finally {
      if (child?.exitCode === null && child?.signalCode === null) child.kill('SIGTERM');
      if (completion) await completion;
      if (child) { const cleanup = JSON.parse(await readFile(join(dir, 'cleanup'), 'utf8')); assert.equal(cleanup.joined && cleanup.group_empty, true); }
      await rm(dir, { recursive: true, force: true });
    }
  });
}


test('authentication metadata is bounded and never derived from task text', () => {
  for (const source of [
    {error:'authentication_failed',errors:['x'.repeat(8192)]},
    {code:'oauth_org_not_allowed',message:'x'.repeat(8192)},
    {error:'cloud_credential_error'}, {status:401}, {status:403},
    {errors:['403 forbidden PRIVATE']}, {message:'OAuth login expired PRIVATE'},
  ]) assert.equal(nativeEffortAuthenticationFailure(source),true);
  for (const source of [
    {status:'401'}, {status:500}, {error:'rate_limit'}, {error:'overloaded'},
    {result:'authentication failed',structured_output:{error:'authentication_failed'}},
    {message:'x'.repeat(4096)+'authentication failed'},
    {errors:[...Array(16).fill('ordinary'), 'authentication failed']},
  ]) assert.equal(nativeEffortAuthenticationFailure(source),false);
});
