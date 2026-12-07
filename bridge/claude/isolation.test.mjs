import { createHash } from 'node:crypto';
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { isolatedSettings, isolatedEnvironment, assertIsolatedInitialization, assertSkillAcknowledgement, assertSelectedInitialization, selectedInitializationRefusalOutputs, assertNativeTaskPolicy, assertNativeTaskAcknowledgement, assertNativeTaskInitialization } from './isolation.mjs';
import { mkdtemp, readFile, writeFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { spawn } from 'node:child_process';

test('managed environment overrides inherited compaction settings', () => {
  const environment = { DISABLE_COMPACT: '0', DISABLE_AUTO_COMPACT: '0', ...isolatedEnvironment };
  assert.equal(environment.DISABLE_COMPACT, '1');
  assert.equal(environment.DISABLE_AUTO_COMPACT, '1');
  for (const name of ['autoCompactEnabled', 'precomputeCompactionEnabled', 'idleCompaction']) {
    assert.equal(isolatedSettings[name], false);
  }
});

test('known builtin native hooks are explicitly disabled', () => {
  for (const name of ['agents-md', 'telemetry', 'privacy', 'plugin-authoring', 'easel', 'verbs']) {
    assert.equal(isolatedSettings.enabledPlugins['cc-plugin-' + name + '@builtin'], false);
  }
});

test('bridge closes an unexpected init and denies native work before verification', async () => {
  const dir = await mkdtemp(join(tmpdir(), 'bridge-isolation-'));
  try {
    await writeFile(join(dir, 'broker-stream.mjs'), await readFile(new URL('./broker-stream.mjs', import.meta.url)));
    await writeFile(join(dir, 'native-effort.mjs'), await readFile(new URL('./native-effort.mjs', import.meta.url)));
    await writeFile(join(dir, 'isolation.mjs'), await readFile(new URL('./isolation.mjs', import.meta.url)));
    await writeFile(join(dir, 'sdk.mjs'), `
      import { writeFileSync } from 'node:fs';
      export const tool = () => {}; export const createSdkMcpServer = () => {};
      export function query({options}) {
        return {
          close() { writeFileSync(${JSON.stringify(join(dir, 'closed'))}, 'yes'); },
          async *[Symbol.asyncIterator]() {
            const outcome = await options.hooks.PreToolUse[0].hooks[0]({tool_name:'Read',tool_use_id:'unexpected',tool_input:{}});
            writeFileSync(${JSON.stringify(join(dir, 'permit'))},JSON.stringify(outcome));
            yield {type:'system',subtype:'init',plugins:[{name:'unknown',path:'builtin'}],skills:[],tools:['Read']};
            yield {type:'result',subtype:'success',result:'MUST_NOT_ACCEPT'};
          }
        };
      }
    `);
    const source = (await readFile(new URL('./bridge.mjs', import.meta.url), 'utf8'))
      .replace("from '@anthropic-ai/claude-agent-sdk'", "from './sdk.mjs'")
      .replace("import { z } from 'zod';", 'const z = {};')
      .replace(/^const sdkMetadata = .*$/m, 'const sdkMetadata = {version: sdkVersion};');
    await writeFile(join(dir, 'bridge.mjs'), source);
    const child = spawn(process.execPath, [join(dir, 'bridge.mjs')], { stdio: ['pipe', 'pipe', 'pipe'] });
    let stdout = '', stderr = '';
    child.stdout.on('data', data => { stdout += data; if (stdout.includes('"type":"result"')) child.stdin.end(); });
    child.stderr.on('data', data => { stderr += data; });
    const timer = setTimeout(() => child.kill('SIGKILL'), 5000);
    const code = await new Promise((resolve, reject) => {
      child.on('error', reject); child.on('close', resolve);
      child.stdin.write(JSON.stringify({ version: 2, type: 'turn_start', workspace: dir, tools: ['Read'], prompt: 'fixture' }) + '\n');
    }).finally(() => clearTimeout(timer));
    assert.equal(code, 1, stderr);
    const frames = stdout.trim().split('\n').map(line => JSON.parse(line));
    assert.equal(frames.at(-1).status, 'failed');
    assert.match(frames.at(-1).error, /isolation/);
    assert.equal(frames.some(frame => frame.type === 'native_request'), false);
    assert.equal(await readFile(join(dir, 'closed'), 'utf8'), 'yes');
    assert.equal(JSON.parse(await readFile(join(dir, 'permit'), 'utf8')).hookSpecificOutput.permissionDecision, 'deny');
  } finally { await rm(dir, { recursive: true, force: true }); }
});

test('reject unknown plugins, missing evidence, skills and delegation while retaining ordinary native tools', () => {
  const clean = { plugins: [], skills: [], tools: ['Read', 'Bash'] };
  assert.doesNotThrow(() => assertIsolatedInitialization(clean));
  for (const changes of [
    { plugins: [{ name: 'new-builtin', path: 'builtin' }] }, { plugins: undefined },
    { skills: ['repo-skill'] }, { skills: undefined }, { tools: undefined },
    { tools: ['Skill'] }, { tools: ['Agent'] }, { tools: ['Task'] },
    { plugin_errors: [{ type: 'unknown' }] }, { plugin_errors: {} },
  ]) assert.throws(() => assertIsolatedInitialization({ ...clean, ...changes }), /isolation/);
});

test('selected skill requires qualified acknowledgement and exact later plugin set', () => {
  const init = {claude_code_version:'2.1.334',plugins_applied:true,hooks_applied:true,hook_on_failure_supported:true,commands:[{name:'aw-probe:probe'}]};
  assert.doesNotThrow(() => assertSkillAcknowledgement(init,'aw-probe:probe'));
  for (const changes of [{plugins_applied:false},{plugins_applied:undefined},{commands:[]},{claude_code_version:'2.1.319'},{hooks_applied:false},{hook_on_failure_supported:false}]) assert.throws(() => assertSkillAcknowledgement({...init,...changes},'aw-probe:probe'));
  const skill={name:'probe',qualified:'aw-probe:probe',root:'/owned/plugin'};
  const message={plugins:[{name:'aw-probe',path:skill.root}],skills:['builtin-catalog-name',skill.qualified],tools:['Skill','Read']};
  assert.doesNotThrow(() => assertSelectedInitialization(message,skill));
  for (const changes of [{plugins:[]},{plugins:[...message.plugins,{name:'unknown',path:'builtin'}]},{plugins:[{name:'aw-probe',path:'/foreign'}]},{tools:['Skill','Agent']},{skills:['probe']},{plugin_errors:[{type:'unknown'}]}]) assert.throws(() => assertSelectedInitialization({...message,...changes},skill));
  const childSkill={...skill,child:{type:'aw-child-review'}};
  const childMessage={...message,tools:['Task','Read','Skill']};
  assert.doesNotThrow(()=>assertSelectedInitialization(childMessage,childSkill));
  for(const tools of [['Agent','Read','Skill'],['Task','Read','Skill','Bash'],['Read','Skill'],['Task','Skill']]) assert.throws(()=>assertSelectedInitialization({...childMessage,tools},childSkill));
});

test('native task read-only policy requires exact grants and verified blocking hooks', () => {
  const policy = {mode:'read-only',provider:'claude-sdk',profile:'claude-sdk@0.3.334/native-task-read-only-v1',native_tools:['Read']};
  assert.doesNotThrow(() => assertNativeTaskPolicy(policy,['Read']));
  for (const changes of [{mode:'unrestricted'},{provider:'codex-app-server'},{profile:'future'},{native_tools:['Bash']},{native_tools:['Read','Read']}]) assert.throws(() => assertNativeTaskPolicy({...policy,...changes},['Read']));
  assert.throws(() => assertNativeTaskPolicy(policy,['Read','Bash']));
  const acknowledgement={claude_code_version:'2.1.334',hooks_applied:true,hook_on_failure_supported:true};
  assert.doesNotThrow(() => assertNativeTaskAcknowledgement(acknowledgement));
  for (const changes of [{claude_code_version:'future'},{hooks_applied:false},{hook_on_failure_supported:undefined}]) assert.throws(() => assertNativeTaskAcknowledgement({...acknowledgement,...changes}));
  const init={plugins:[],skills:[],tools:['Read']};
  assert.doesNotThrow(() => assertNativeTaskInitialization(init,policy,false));
  assert.doesNotThrow(() => assertNativeTaskInitialization({...init,tools:['StructuredOutput','Read']},policy,true));
  for (const tools of [[],['Read','Bash'],['Read','WebFetch'],['Read','mcp__broker__write'],['Read','Read'],['Read','StructuredOutput']]) assert.throws(() => assertNativeTaskInitialization({...init,tools},policy,false));
});

test('selected init refusal preserves exact SDK value and original guard error', () => {
  const skill = { name: 'probe', qualified: 'aw-probe:probe', root: '/owned/plugin', child: { type: 'aw-child-review' } };
  const message = { type: 'system', subtype: 'init', session_id: 'original-session', plugins: [{ name: 'aw-probe', path: skill.root }], skills: [skill.qualified], tools: ['Task', 'Read', 'Skill', 'StructuredOutput'] };
  let refused;
  try { assertSelectedInitialization(message, skill); } catch (error) { refused = error; }
  assert.equal(refused?.message, 'Provider initialization differs from admitted skill/plugin set');
  const outputs = selectedInitializationRefusalOutputs(refused);
  assert.deepEqual(Object.keys(outputs), ['native_selected_init_refusal_diagnostic']);
  assert.equal(typeof outputs.native_selected_init_refusal_diagnostic, 'string');
  const diagnostic = JSON.parse(outputs.native_selected_init_refusal_diagnostic);
  assert.equal(diagnostic.raw, JSON.stringify(message));
  assert.deepEqual(JSON.parse(diagnostic.raw), message);
  assert.equal(diagnostic.bytes, Buffer.byteLength(diagnostic.raw));
  assert.equal(diagnostic.sha256, createHash('sha256').update(diagnostic.raw).digest('hex'));
  assert.equal(diagnostic.raw_scope, 'sdk.system/init');
  assert.ok(Buffer.byteLength(outputs.native_selected_init_refusal_diagnostic) <= 1 << 20);
  assert.deepEqual(message.tools, ['Task', 'Read', 'Skill', 'StructuredOutput']);
});

test('selected init refusal bounds oversized exact data and never replaces refusal', () => {
  const message = { plugins: [], skills: [], tools: [], untrusted: '"\\'.repeat(1 << 20) };
  let refused;
  try { assertSelectedInitialization(message, { name: 'probe' }); } catch (error) { refused = error; }
  assert.equal(refused?.message, 'Provider initialization differs from admitted skill/plugin set');
  const text = selectedInitializationRefusalOutputs(refused).native_selected_init_refusal_diagnostic;
  const diagnostic = JSON.parse(text), raw = JSON.stringify(message);
  assert.equal(diagnostic.raw, undefined);
  assert.equal(diagnostic.bytes, Buffer.byteLength(raw));
  assert.equal(diagnostic.sha256, createHash('sha256').update(raw).digest('hex'));
  assert.equal(diagnostic.raw_omitted, 'serialized_diagnostic_exceeds_1MiB');
  assert.ok(Buffer.byteLength(text) <= 1 << 20);
});

test('selected init success and unrelated errors cannot invent refusal output', () => {
  const skill = { name: 'probe', qualified: 'aw-probe:probe', root: '/owned/plugin', child: { type: 'aw-child-review' } };
  assert.doesNotThrow(() => assertSelectedInitialization({ plugins: [{ name: 'aw-probe', path: skill.root }], skills: [skill.qualified], tools: ['Task', 'Read', 'Skill'] }, skill));
  assert.deepEqual(selectedInitializationRefusalOutputs(undefined), {});
  assert.deepEqual(selectedInitializationRefusalOutputs(new Error('Provider initialization differs from admitted skill/plugin set')), {});
  assert.deepEqual(selectedInitializationRefusalOutputs({ native_selected_init_refusal_diagnostic: 'forged' }), {});
});

test('actual bridge catch returns only rejected SDK init diagnostic in ordinary outputs', async () => {
  const dir = await mkdtemp(join(tmpdir(), 'bridge-selected-init-refusal-'));
  try {
    for (const name of ['broker-stream.mjs', 'native-effort.mjs', 'isolation.mjs']) await writeFile(join(dir, name), await readFile(new URL('./' + name, import.meta.url)));
    const rejected = { type: 'system', subtype: 'init', session_id: 'refused-original', plugins: [], skills: [], tools: ['Skill', 'Read'], diagnostic_marker: 'synthetic-owned-secret-271' };
    await writeFile(join(dir, 'sdk.mjs'), `
      export const tool=()=>{}; export const createSdkMcpServer=()=>{};
      export function query() { return {
        close() {},
        async initializationResult() { return {claude_code_version:'2.1.334',plugins_applied:true,hooks_applied:true,hook_on_failure_supported:true,commands:[{name:'aw-probe:probe'}]}; },
        async *[Symbol.asyncIterator]() { yield ${JSON.stringify(rejected)}; throw new Error('unexpected continued provider iteration'); }
      }; }
    `);
    const source = (await readFile(new URL('./bridge.mjs', import.meta.url), 'utf8'))
      .replace("from '@anthropic-ai/claude-agent-sdk'", "from './sdk.mjs'")
      .replace("import { z } from 'zod';", 'const z = {};')
      .replace(/^const sdkMetadata = .*$/m, 'const sdkMetadata = {version: sdkVersion};');
    await writeFile(join(dir, 'bridge.mjs'), source);
    const child = spawn(process.execPath, [join(dir, 'bridge.mjs')], {stdio:['pipe','pipe','pipe']});
    let stdout='', stderr='';
    child.stdout.on('data', data=>{stdout+=data;if(stdout.includes('"type":"result"'))child.stdin.end();});
    child.stderr.on('data', data=>{stderr+=data;});
    const timer=setTimeout(()=>child.kill('SIGKILL'),5000);
    const code=await new Promise((resolve,reject)=>{
      child.on('error',reject);child.on('close',resolve);
      child.stdin.write(JSON.stringify({version:2,type:'turn_start',workspace:dir,tools:['Skill','Read'],prompt:'fixture',skill:{name:'probe',qualified:'aw-probe:probe',root:'/owned/plugin',arguments:'',profile:'claude-sdk@0.3.334/local-skill-v1'}})+'\n');
    }).finally(()=>clearTimeout(timer));
    assert.equal(code,1,stderr);
    const frames=stdout.trim().split('\n').map(line=>JSON.parse(line));
    const terminal=frames.at(-1);
    assert.equal(terminal.type,'result');assert.equal(terminal.status,'failed');
    assert.equal(terminal.error,'Error: Provider initialization differs from admitted skill/plugin set');
    const text=terminal.outputs.native_selected_init_refusal_diagnostic;
    assert.equal(typeof text,'string');
    assert.deepEqual(JSON.parse(JSON.parse(text).raw),rejected);
    assert.equal(frames.some(frame=>frame.type==='native_request'||frame.type==='skill_child_evidence'),false);
  } finally { await rm(dir,{recursive:true,force:true}); }
});

test('selected child init admits only the original schema formatting tool', () => {
  const skill={name:'probe',qualified:'aw-probe:probe',root:'/owned/plugin',child:{type:'aw-child-review'}};
  const init={type:'system',subtype:'init',plugins:[{name:'aw-probe',path:skill.root}],skills:[skill.qualified],tools:['Task','Read','Skill']};
  assert.doesNotThrow(()=>assertSelectedInitialization(init,skill,false));
  assert.doesNotThrow(()=>assertSelectedInitialization({...init,tools:[...init.tools,'StructuredOutput']},skill,true));
  for (const [formatting,tools] of [
    [true,['Task','Read','Skill']],
    [true,['Task','Read','Skill','StructuredOutput','Bash']],
    [true,['Task','Read','Skill','StructuredOutput','StructuredOutput']],
    [true,['Task','Read','Skill','Skill']],
    [true,['Agent','Read','Skill','StructuredOutput']],
    [true,['Task','Skill','StructuredOutput']],
    [false,['Task','Read','Skill','StructuredOutput']],
    [false,['Task','Read','Skill','Bash']],
    [false,['Task','Read','Read']],
  ]) {
    assert.throws(()=>assertSelectedInitialization({...init,tools},skill,formatting),/Provider initialization differs from admitted skill\/plugin set/);
  }
  for(const changes of [{plugins:[]},{plugins:[{name:'aw-probe',path:'/foreign'}]},{skills:[]},{plugin_errors:['injured']}]) {
    assert.throws(()=>assertSelectedInitialization({...init,tools:[...init.tools,'StructuredOutput'],...changes},skill,true));
  }
});

test('actual bridge selected child init derives formatting solely from original schema', async () => {
  for (const [schema,formatting,accepted] of [[false,false,true],[true,true,true],[true,false,false],[false,true,false]]) {
    const dir=await mkdtemp(join(tmpdir(),'bridge-child-formatting-'));
    try {
      for(const name of ['broker-stream.mjs','native-effort.mjs','isolation.mjs'])await writeFile(join(dir,name),await readFile(new URL('./'+name,import.meta.url)));
      const init={type:'system',subtype:'init',session_id:'original-child-profile',plugins:[{name:'aw-probe',path:'/owned/plugin'}],skills:['aw-probe:probe'],tools:['Task','Read','Skill',...(formatting?['StructuredOutput']:[])]};
      await writeFile(join(dir,'sdk.mjs'),`
        export const tool=()=>{};export const createSdkMcpServer=()=>{};
        export function query(){return{
          close(){},
          async initializationResult(){return{claude_code_version:'2.1.334',plugins_applied:true,hooks_applied:true,hook_on_failure_supported:true,commands:[{name:'aw-probe:probe'}]};},
          async *[Symbol.asyncIterator](){yield ${JSON.stringify(init)};throw new Error('original-post-init-marker');}
        };}
      `);
      const source=(await readFile(new URL('./bridge.mjs',import.meta.url),'utf8'))
        .replace("from '@anthropic-ai/claude-agent-sdk'","from './sdk.mjs'")
        .replace("import { z } from 'zod';",'const z = {};')
        .replace(/^const sdkMetadata = .*$/m,'const sdkMetadata = {version:sdkVersion};');
      await writeFile(join(dir,'bridge.mjs'),source);
      const child=spawn(process.execPath,[join(dir,'bridge.mjs')],{stdio:['pipe','pipe','pipe']});
      let stdout='',stderr='';
      child.stdout.on('data',data=>{stdout+=data;if(stdout.includes('"type":"result"'))child.stdin.end();});child.stderr.on('data',data=>{stderr+=data;});
      const timer=setTimeout(()=>child.kill('SIGKILL'),5000);
      const code=await new Promise((resolve,reject)=>{
        child.on('error',reject);child.on('close',resolve);
        child.stdin.write(JSON.stringify({version:2,type:'turn_start',workspace:dir,model:'claude-sonnet-4-6',tools:['Agent','Read','Skill'],prompt:'fixture',...(schema?{schema:{type:'object'}}:{}),skill:{name:'probe',qualified:'aw-probe:probe',root:'/owned/plugin',arguments:'',profile:'claude-sdk@0.3.334/sonnet46-one-read-child-v1',child:{name:'review',type:'aw-child-review',model:'claude-sonnet-4-6',effort:'high',max_turns:2,max_calls:1,background:false,prompt:'original-child',description:'original-desc',resources:['/owned/plugin/skills/probe/refs/rules.md']}}})+'\n');
      }).finally(()=>clearTimeout(timer));
      assert.equal(code,1,stderr);
      const frames=stdout.trim().split('\n').map(line=>JSON.parse(line));const terminal=frames.at(-1);
      assert.equal(terminal.status,'failed');
      if(accepted){
        assert.equal(terminal.error,'Error: original-post-init-marker');
        assert.equal(terminal.outputs.native_selected_init_refusal_diagnostic,undefined);
        assert.equal(frames.some(frame=>frame.type==='progress'&&frame.data?.type==='discovery_isolation'),true);
      }else{
        assert.equal(terminal.error,'Error: Provider initialization differs from admitted skill/plugin set');
        assert.deepEqual(JSON.parse(JSON.parse(terminal.outputs.native_selected_init_refusal_diagnostic).raw),init);
      }
      assert.equal(frames.some(frame=>frame.type==='native_request'||frame.type==='skill_child_evidence'),false);
    }finally{await rm(dir,{recursive:true,force:true});}
  }
});
