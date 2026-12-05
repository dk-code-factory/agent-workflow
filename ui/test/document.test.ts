import { describe, expect, it, vi } from 'vitest';
import { WorkflowDocument } from '../src/document';
import { parseWorkflow } from '../src/validation';
import { references } from '../src/expressions';
import { parseExactYAML } from '../src/exact-yaml';
const source = `# preserved header
name: Example # inline
jobs:
  build:
    outputs:
      result: \${{ steps.step_1.outputs.text }}
    steps:
      # prompt comment
      - uses: agent/run
        with:
          prompt: |
            Hello
            world \${{ inputs.task }}
          agent: claude.yaml
      - argv: [ echo, done ]
  test:
    needs: build
    steps:
      - argv: [ echo, '\${{ needs.build.outputs.result }}' ]
`;
describe('document edits', () => {
  it.each(['010', '+010', '-010', '000', '08', '-00', '0.10000000000000001', '1.0000000000000001', '1.234567890123456789e-20', '-0.0'])('retains exact typed numeric token %s across input and unrelated edits', token => {
    const original = `jobs: {review: {steps: [{uses: agent/run, with: {agent: reviewer.yaml, prompt: Review, input: {fraction: ${token}}}}]}}`;
    const doc = new WorkflowDocument({ source: original });
    const path = ['jobs', 'review', 'steps', 0, 'with', 'input'];
    expect(doc.getFieldYAML(path)).toContain(token);
    doc.setField(['jobs', 'review', 'steps', 0, 'with', 'prompt'], 'Changed');
    expect(doc.getSnapshot().source).toContain(token);
    const fragment = parseExactYAML(`{fraction: ${token}, exact: 9007199254740993}`);
    doc.setField(path, fragment.contents);
    expect(doc.getFieldYAML(path)).toContain(token);
    expect(doc.getSnapshot().source).toContain('9007199254740993');
    doc.undo(); expect(doc.getSnapshot().source).toContain(token);
    doc.redo(); expect(doc.getSnapshot().source).toContain(token);
    expect(doc.getSnapshot().diagnostics.filter(d => d.severity === 'error')).toEqual([]);
  });

  it('reads exact typed input after omitted nulls in steps and nested handlers', () => {
    const source = `jobs:
  review:
    steps:
      - null
      - uses: agent/run
        with:
          agent: reviewer.yaml
          prompt: Review
          input:
            exact: 9007199254740993
        onError:
          - null
          - uses: agent/run
            with: {agent: reviewer.yaml, prompt: Recover, input: [9007199254740995, null]}
`;
    const doc = new WorkflowDocument({ source });
    expect(doc.getFieldYAML(['jobs', 'review', 'steps', 0, 'with', 'input'])).toContain('9007199254740993');
    expect(doc.getFieldYAML(['jobs', 'review', 'steps', 0, 'onError', 0, 'with', 'input'])).toContain('9007199254740995');
    expect(doc.getSnapshot().source).toBe(source);
    doc.setField(['jobs', 'review', 'steps', 0, 'with', 'prompt'], 'Changed');
    expect(doc.getFieldYAML(['jobs', 'review', 'steps', 0, 'with', 'input'])).toContain('9007199254740993');
    expect(doc.getFieldYAML(['jobs', 'review', 'steps', 0, 'onError', 0, 'with', 'input'])).toContain('9007199254740995');
  });

  it('preserves named schemas and references through edits, history and reparsing', () => {
    const original = `# shared contract
schemas:
  Review:
    # keep schema name
    type: object
    properties: { approved: { type: boolean } }
jobs:
  build:
    steps:
      - uses: agent/run
        with: { prompt: Review, output: { schema: Review, repair-attempts: 0 }, agent: claude.yaml }
`;
    const doc = new WorkflowDocument({ source: original });
    expect(doc.getSnapshot().diagnostics.filter(d => d.severity === 'error')).toEqual([]);
    doc.setField(['jobs', 'build', 'steps', 0, 'with', 'prompt'], 'Review carefully');
    const edited = doc.getSnapshot();
    expect(edited.workflow!.schemas).toEqual({ Review: { type: 'object', properties: { approved: { type: 'boolean' } } } });
    expect(edited.workflow!.jobs.build.steps![0].with!.output).toEqual({ schema: 'Review', 'repair-attempts': 0 });
    expect(edited.source).toContain('# keep schema name');
    expect(parseWorkflow(edited.source).workflow).toEqual(edited.workflow);
    doc.undo(); expect(doc.getSnapshot().source).toBe(original);
    doc.redo(); expect(doc.getSnapshot().source).toBe(edited.source);
    doc.setField(['jobs', 'build', 'steps', 0, 'with', 'output', 'schema'], 'Missing');
    expect(doc.getSnapshot().diagnostics).toContainEqual(expect.objectContaining({ code: 'schema-reference', path: ['jobs', 'build', 'steps', 0, 'with', 'output', 'schema'] }));
  });
  it.each([
    ['Review: null', ['schemas', 'Review'], 'Expected a schema mapping'],
    ['Review: string', ['schemas', 'Review'], 'Expected a schema mapping'],
    ['Review: {$ref: other.json}', ['schemas', 'Review', '$ref'], 'Unsupported schema keyword'],
    ['Review: {type: array, items: {$ref: other.json}}', ['schemas', 'Review', 'items', '$ref'], 'Unsupported schema keyword'],
    ['Review: {type: object, properties: {answer: {anyOf: []}}}', ['schemas', 'Review', 'properties', 'answer', 'anyOf'], 'Unsupported schema keyword'],
  ])('reports named-schema declarations at their original field: %s', (declaration, path, message) => {
    const text = `schemas: { ${declaration} }
jobs: { build: { steps: [ { uses: agent/run, with: { prompt: Review, agent: claude.yaml } } ] } }
`;
    const doc = new WorkflowDocument({ source: text });
    expect(doc.getSnapshot().diagnostics).toContainEqual(expect.objectContaining({ code: 'schema', path, message: expect.stringContaining(message) }));
    doc.setField(['name'], 'Still a draft');
    expect(doc.getSnapshot().workflow!.schemas!.Review).toEqual(parseWorkflow(text).workflow!.schemas!.Review);
  });
  it('rewrites named schema expression values while preserving property names and enum object keys', () => {
    const doc = new WorkflowDocument({ source: `schemas:
  Review:
    type: object
    description: '\${{ inputs.task }}'
    properties: { $ref: { enum: [ { $ref: literal } ] } }
jobs: { build: { steps: [ { uses: agent/run, with: { prompt: '\${{ inputs.task }}', output: { schema: Review }, agent: claude.yaml } } ] } }
` });
    expect(doc.getSnapshot().diagnostics.filter(d => d.severity === 'error')).toEqual([]);
    doc.setField(['on', 'workflow_call', 'inputs'], { task: { type: 'string' } });
    doc.renameEntry(['on', 'workflow_call', 'inputs', 'task'], 'request');
    expect(doc.getSnapshot().workflow!.schemas!.Review.description).toBe('${{ inputs.request }}');
    expect(doc.getSnapshot().workflow!.schemas!.Review.properties).toEqual({ $ref: { enum: [{ $ref: 'literal' }] } });
    expect(doc.getSnapshot().workflow!.jobs.build.steps![0].with!.prompt).toBe('${{ inputs.request }}');
  });
  it('tracks callable references in named schema values through rename, history and deletion', () => {
    const original = `on: { workflow_call: { inputs: { task: { type: string } } } }
schemas:
  Review: { type: string, enum: [ '\${{ inputs.task }}' ] }
jobs: { build: { steps: [ { uses: agent/run, with: { prompt: Review, output: { schema: Review }, agent: claude.yaml } } ] } }
`;
    const doc = new WorkflowDocument({ source: original });
    expect(doc.getSnapshot().diagnostics.filter(d => d.code === 'expression-reference')).toEqual([]);
    doc.renameEntry(['on', 'workflow_call', 'inputs', 'task'], 'request');
    expect(doc.getSnapshot().workflow!.schemas!.Review.enum).toEqual(['${{ inputs.request }}']);
    doc.undo(); expect(doc.getSnapshot().source).toBe(original);
    doc.redo();
    expect(doc.entryDeletionImpact(['on', 'workflow_call', 'inputs', 'request'])).toContainEqual(['schemas', 'Review', 'enum', 0]);
    expect(() => doc.deleteEntry(['on', 'workflow_call', 'inputs', 'request'])).toThrow('references');
    doc.deleteEntry(['on', 'workflow_call', 'inputs', 'request'], true);
    expect(doc.getSnapshot().diagnostics).toContainEqual(expect.objectContaining({ code: 'expression-reference', path: ['schemas', 'Review', 'enum', 0], message: 'Unknown inputs reference "request"' }));
  });
  it('checks named step and dependency references in each consuming job context', () => {
    const doc = new WorkflowDocument({ source: `schemas:
  Review: { type: string, enum: [ '\${{ steps.local.outputs.text }}', '\${{ needs.build.outputs.result }}' ] }
jobs:
  build: { outputs: { result: done }, steps: [ { argv: [ echo, done ] } ] }
  review:
    needs: build
    steps:
      - { id: local, argv: [ echo, local ] }
      - { uses: agent/run, with: { prompt: Review, output: { schema: Review }, agent: claude.yaml } }
  second:
    needs: build
    steps:
      - { id: local, argv: [ echo, second ] }
      - { with: { output: { schema: Review }, agent: claude.yaml, prompt: Review }, uses: agent/run }
` });
    expect(doc.getSnapshot().diagnostics.filter(d => d.code.startsWith('expression-'))).toEqual([]);
    doc.setField(['jobs', 'second', 'needs'], []);
    expect(doc.getSnapshot().diagnostics).toContainEqual(expect.objectContaining({ code: 'expression-dependency', path: ['schemas', 'Review', 'enum', 1], message: expect.stringContaining('"second"') }));
    doc.setField(['jobs', 'second', 'steps', 0, 'id'], 'other');
    expect(doc.getSnapshot().diagnostics).toContainEqual(expect.objectContaining({ code: 'expression-reference', path: ['schemas', 'Review', 'enum', 0], message: 'Unknown steps reference "local"' }));
  });
  it.each([false, true])('renames local named-schema references with shared consumers: %s', shared => {
    const original = `schemas:\n  Review: # preserve declaration comment\n    type: string\n    enum: ['\${{ steps.local.outputs.text }}']\n  Review_review: {type: boolean}\njobs:\n  review:\n    steps:\n      - {id: local, argv: [echo, local]}\n      - {uses: agent/run, with: {agent: claude.yaml, prompt: Review, output: {schema: Review, repair: false}}}\n      - {uses: agent/run, with: {agent: claude.yaml, prompt: Again, output: {schema: Review}}}\n${shared ? '  second:\n    steps:\n      - {id: local, argv: [echo, second]}\n      - {uses: agent/run, with: {agent: claude.yaml, prompt: Review, output: {schema: Review}}}\n' : ''}`;
    const doc = new WorkflowDocument({ source: original });
    doc.renameStep('review', 0, 'renamed');
    const edited = doc.getSnapshot();
    const name = shared ? 'Review_review_2' : 'Review';
    expect(edited.workflow!.schemas![name].enum).toEqual(['${{ steps.renamed.outputs.text }}']);
    expect(edited.workflow!.jobs.review.steps!.slice(1).map(step => (step.with!.output as any).schema)).toEqual([name, name]);
    expect((edited.workflow!.jobs.review.steps![1].with!.output as any).repair).toBe(false);
    expect(edited.source).toContain('# preserve declaration comment');
    expect(parseWorkflow(edited.source).workflow).toEqual(edited.workflow);
    expect(edited.diagnostics.filter(d => d.code === 'expression-reference')).toEqual([]);
    if (shared) {
      expect(edited.workflow!.schemas!.Review.enum).toEqual(['${{ steps.local.outputs.text }}']);
      expect((edited.workflow!.jobs.second.steps![1].with!.output as any).schema).toBe('Review');
    }
    doc.undo(); expect(doc.getSnapshot().source).toBe(original);
    doc.redo(); expect(doc.getSnapshot().source).toBe(edited.source);
  });
  it('includes consumed named schemas in step deletion impact and requires confirmation', () => {
    const doc = new WorkflowDocument({ source: `schemas: { Review: { enum: [ '\${{ steps.local.outputs.text }}' ] }, Unused: { enum: [ '\${{ steps.local.outputs.text }}' ] } }
jobs:
  review:
    steps:
      - { id: local, argv: [ echo, local ] }
      - { with: { output: { schema: Review }, agent: claude.yaml, prompt: Review }, uses: agent/run }
  other: { steps: [ { id: local, argv: [ echo, other ] } ] }
` });
    expect(doc.deletionImpact('review', 0)).toEqual([['schemas', 'Review', 'enum', 0]]);
    expect(doc.deletionImpact('other', 0)).toEqual([]);
    const original = doc.getSnapshot().source;
    expect(() => doc.deleteStep('review', 0)).toThrow('references');
    expect(doc.getSnapshot().source).toBe(original);
    doc.deleteStep('review', 0, true);
    expect(doc.getSnapshot().diagnostics).toContainEqual(expect.objectContaining({ code: 'expression-reference', path: ['schemas', 'Review', 'enum', 0], message: 'Unknown steps reference "local"' }));
    doc.undo(); expect(doc.getSnapshot().source).toBe(original);
  });
  it('keeps agent parameters, YAML comments and block prompts across definition changes', () => {
    const doc = new WorkflowDocument({ source });
    const before = doc.getSnapshot().workflow!.jobs.build.steps![0].with!;
    doc.setField(['jobs', 'build', 'steps', 0, 'with', 'agent'], 'codex.yaml');
    const changed = doc.getSnapshot().source;
    expect(doc.getSnapshot().workflow!.jobs.build.steps![0].with).toEqual({ ...before, agent: 'codex.yaml' });
    expect(changed).not.toBe(source);
    expect(changed).toContain('# prompt comment');
    expect(changed).toContain('prompt: |');
    expect(changed).toContain('# preserved header');
    doc.undo(); expect(doc.getSnapshot().source).toBe(source);
    doc.redo(); expect(doc.getSnapshot().source).toBe(changed);
    expect(doc.getSnapshot().workflow!.jobs.build.steps![0].with!.agent).toBe('codex.yaml');
  });
  it('retains common controller parameters and initializes null action parameters', () => {
    const doc = new WorkflowDocument({ source: `jobs: { build: { steps: [ { uses: git/commit, with: { path: /work, message: Keep } }, { uses: agent/run, with: null } ] } }
` });
    doc.setStepKind('build', 0, 'github/pr');
    expect(doc.getSnapshot().workflow!.jobs.build.steps![0]).toEqual({ uses: 'github/pr', with: { path: '/work' } });
    doc.setStepKind('build', 1, 'agent/run');
    expect(doc.getSnapshot().workflow!.jobs.build.steps![1]).toEqual({uses: 'agent/run', with: {agent: '', prompt: ''}});
  });
  it('creates an action parameter mapping when converting a command', () => {
    const original = 'jobs: {build: {steps: [{id: run, argv: [echo, before], timeout: 2m}]}}';
    const doc = new WorkflowDocument({ source: original });
    doc.setStepKind('build', 0, 'agent/run');
    expect(doc.getSnapshot().workflow!.jobs.build.steps![0]).toEqual({id: 'run', uses: 'agent/run', with: {agent: "", prompt: ''}});
    doc.undo(); expect(doc.getSnapshot().source).toBe(original);
  });
  it.each(['argv', 'shell'])('initializes a usable %s command when imported command fields are empty', kind => {
    const original = `jobs: { build: { steps: [ { id: run, uses: agent/run, with: { prompt: Hello, agent: claude.yaml }, argv: [], run: '' } ] } }
`;
    const doc = new WorkflowDocument({ source: original });
    expect(doc.getSnapshot().diagnostics).toEqual([]);
    doc.setStepKind('build', 0, kind);
    expect(doc.getSnapshot().workflow!.jobs.build.steps![0]).toEqual(kind === 'argv'
      ? { id: 'run', argv: ['echo', 'Hello'] }
      : { id: 'run', shell: 'sh', run: 'echo Hello' });
    expect(doc.getSnapshot().diagnostics).toEqual([]);
    doc.undo(); expect(doc.getSnapshot().source).toBe(original);
  });
  it('exports untouched source byte for byte, including CRLF', () => {
    const text = source.replaceAll('\n', '\r\n');
    expect(new WorkflowDocument({ source: text }).getSnapshot().source).toBe(text);
  });
  it('preserves comments, block prompts, ordering, and imported fields', () => {
    const doc = new WorkflowDocument({ source: source + 'imported: keep\n' });
    doc.setField(['name'], 'Renamed');
    const text = doc.getSnapshot().source;
    expect(text).toContain('# preserved header'); expect(text).toContain('# inline'); expect(text).toContain('# prompt comment'); expect(text).toContain('prompt: |'); expect(text).toContain('imported: keep');
    expect(text.indexOf('build:')).toBeLessThan(text.indexOf('test:'));
  });
  it('renames jobs atomically in dependencies and recognized expression paths', () => {
    const doc = new WorkflowDocument({ source }); doc.renameJob('build', 'compile');
    expect(doc.getSnapshot().workflow!.jobs.test.needs).toEqual(['compile']);
    expect(doc.getSnapshot().source).toContain('needs.compile.outputs.result');
    doc.undo(); expect(doc.getSnapshot().source).toBe(source);
  });
  it('skips quoted literals and plain prose in expression rewriting', () => {
    const text = `plain needs.build.outputs.x \${{ 'needs.build.outputs.x' == needs.build.outputs.x }}`;
    const doc = new WorkflowDocument({ source }); doc.setField(['jobs', 'build', 'steps', 0, 'with', 'prompt'], text); doc.renameJob('build', 'compile');
    expect(doc.getSnapshot().workflow!.jobs.compile.steps![0].with!.prompt).toBe(`plain needs.build.outputs.x \${{ 'needs.build.outputs.x' == needs.compile.outputs.x }}`);
    expect(references(text)).toHaveLength(1);
  });
  it('materializes implicit IDs before reorder and deletion', () => {
    const doc = new WorkflowDocument({ source }); doc.moveStep('build', 0, 1);
    expect(doc.getSnapshot().workflow!.jobs.build.steps!.map(s => s.id)).toEqual(['step_2', 'step_1']);
    expect(doc.getSnapshot().diagnostics.filter(d => d.code === 'expression-reference')).toEqual([]);
    doc.deleteStep('build', 0); expect(doc.getSnapshot().workflow!.jobs.build.steps![0].id).toBe('step_1');
  });
  it('renames only local step references', () => {
    const doc = new WorkflowDocument({ source }); doc.renameStep('build', 0, 'ask');
    expect(doc.getSnapshot().source).toContain('steps.ask.outputs.text');
    expect(doc.getSnapshot().source).not.toContain('steps.step_1.outputs.text');
  });
  it('renames bare conditions and repeat expressions without rewriting prose or quoted operands', () => {
    const doc = new WorkflowDocument({ source });
    doc.setField(['jobs', 'test', 'if'], "needs.build.status == 'success' and 'needs.build.status' != ''");
    doc.setField(['jobs', 'build', 'steps', 1, 'if'], 'not steps.step_1.outputs.failed');
    doc.setField(['jobs', 'build', 'repeat'], { 'max-attempts': 3, until: 'steps.step_1.outputs.done == true' });
    doc.setField(['jobs', 'build', 'steps', 0, 'with', 'prompt'], 'plain steps.step_1.outputs.done');
    doc.renameJob('build', 'compile'); doc.renameStep('compile', 0, 'ask');
    const workflow = doc.getSnapshot().workflow!;
    expect(workflow.jobs.test.if).toBe("needs.compile.status == 'success' and 'needs.build.status' != ''");
    expect(workflow.jobs.compile.steps![1].if).toBe('not steps.ask.outputs.failed');
    expect(workflow.jobs.compile.repeat!.until).toBe('steps.ask.outputs.done == true');
    expect(workflow.jobs.compile.steps![0].with!.prompt).toBe('plain steps.step_1.outputs.done');
    expect(doc.getSnapshot().diagnostics.filter(d => d.code === 'expression-reference')).toEqual([]);
  });
  it('includes bare condition and whole-object references in deletion impacts and diagnostics', () => {
    const doc = new WorkflowDocument({ source });
    doc.setField(['jobs', 'test', 'if'], 'needs.build');
    doc.setField(['jobs', 'build', 'steps', 1, 'if'], 'steps.step_1');
    doc.setField(['jobs', 'build', 'repeat'], { 'max-attempts': 3, until: '${{ steps.step_1.outputs.done }}' });
    expect(doc.deletionImpact('build')).toContainEqual(['jobs', 'test', 'if']);
    expect(doc.deletionImpact('build', 0)).toEqual(expect.arrayContaining([
      ['jobs', 'build', 'steps', 1, 'if'], ['jobs', 'build', 'repeat', 'until'],
    ]));
    doc.deleteStep('build', 0, true);
    expect(doc.getSnapshot().diagnostics.filter(d => d.code === 'expression-reference').map(d => d.path)).toContainEqual(['jobs', 'build', 'steps', 0, 'if']);
    doc.deleteJob('build', true);
    expect(doc.getSnapshot().diagnostics.filter(d => d.code === 'expression-reference').map(d => d.path)).toContainEqual(['jobs', 'test', 'if']);
  });
  it('renames callable entries and job outputs atomically while preserving comments and order', () => {
    const doc = new WorkflowDocument({ source: `# callable\non:\n  workflow_call:\n    inputs:\n      task: # input comment\n        type: string\n      other: {type: string}\n    secrets:\n      token: {required: true}\n    outputs:\n      result: {value: '\${{ jobs.build.outputs.result }}'}\njobs:\n  build:\n    outputs:\n      result: '\${{ inputs.task }}' # output comment\n    steps:\n      - argv: [echo, '\${{ secrets.token }}']\n  test:\n    needs: build\n    if: needs.build.outputs.result != ''\n    steps:\n      - argv: [echo, 'plain inputs.task and secrets.token']\n` });
    const original = doc.getSnapshot().source;
    doc.renameEntry(['on', 'workflow_call', 'inputs', 'task'], 'request');
    doc.renameEntry(['on', 'workflow_call', 'secrets', 'token'], 'api_key');
    doc.renameEntry(['jobs', 'build', 'outputs', 'result'], 'answer');
    doc.renameEntry(['on', 'workflow_call', 'outputs', 'result'], 'response');
    const snapshot = doc.getSnapshot();
    expect(snapshot.source).toContain('# input comment'); expect(snapshot.source).toContain('# output comment');
    expect(snapshot.source.indexOf('request:')).toBeLessThan(snapshot.source.indexOf('other:'));
    expect(snapshot.workflow!.jobs.test.if).toBe("needs.build.outputs.answer != ''");
    expect(snapshot.workflow!.jobs.build.outputs!.answer).toBe('${{ inputs.request }}');
    expect(snapshot.source).toContain('jobs.build.outputs.answer'); expect(snapshot.source).toContain('secrets.api_key');
    expect(snapshot.source).toContain('plain inputs.task and secrets.token');
    expect(snapshot.diagnostics.filter(d => d.code === 'expression-reference')).toEqual([]);
    doc.undo(); doc.undo(); doc.undo(); doc.undo(); expect(doc.getSnapshot().source).toBe(original);
  });
  it('checks entry names and confirms referenced deletion with dangling interface/output diagnostics', () => {
    const doc = new WorkflowDocument({ source });
    doc.setField(['on', 'workflow_call'], { inputs: { task: { type: 'string' }, other: { type: 'string' } }, secrets: { token: { required: true } }, outputs: { result: { value: '${{ jobs.build.outputs.result }}' } } });
    doc.setField(['jobs', 'test', 'if'], "needs.build.outputs.result != '' and secrets.token != ''");
    expect(() => doc.renameEntry(['on', 'workflow_call', 'inputs', 'task'], 'other')).toThrow('unique');
    expect(() => doc.renameEntry(['on', 'workflow_call', 'inputs', 'task'], 'bad id')).toThrow('valid');
    expect(() => doc.deleteEntry(['on', 'workflow_call', 'inputs', 'task'])).toThrow('confirmation');
    expect(doc.entryDeletionImpact(['jobs', 'build', 'outputs', 'result'])).toContainEqual(['jobs', 'test', 'if']);
    doc.deleteEntry(['on', 'workflow_call', 'inputs', 'task'], true);
    doc.deleteEntry(['on', 'workflow_call', 'secrets', 'token'], true);
    doc.deleteEntry(['jobs', 'build', 'outputs', 'result'], true);
    const messages = doc.getSnapshot().diagnostics.filter(d => d.code === 'expression-reference').map(d => d.message);
    expect(messages).toEqual(expect.arrayContaining(['Unknown inputs reference "task"', 'Secret "token" is not declared in the callable interface; the host must supply it', 'Unknown output "result" of job "build"']));
    expect(doc.getSnapshot().diagnostics.find(d => d.message.startsWith('Secret "token"'))).toMatchObject({ source: 'host', severity: 'warning' });
    doc.deleteEntry(['on', 'workflow_call', 'outputs', 'result']);
    expect(() => doc.renameEntry(['jobs', 'build', 'steps', 0], 'new')).toThrow('entry');
  });
  it('keeps undeclared manual input/secret names and reusable outputs host-dependent', () => {
    const doc = new WorkflowDocument({ source: `jobs:\n  call:\n    uses: workflows/child.yml\n    with: {task: '\${{ inputs.task }}'}\n    secrets: {token: '\${{ secrets.token }}'}\n  test:\n    needs: call\n    steps: [{argv: [echo, '\${{ needs.call.outputs.dynamic }}']}]\n` });
    expect(doc.getSnapshot().diagnostics.filter(d => d.code === 'expression-reference')).toEqual([]);
    expect(() => doc.renameEntry(['jobs', 'call', 'outputs', 'missing'], 'new')).toThrow();
  });
  it('does not rewrite a nested data property that happens to resemble an expression root', () => {
    const doc = new WorkflowDocument({ source });
    doc.setField(['on', 'workflow_call', 'inputs'], { task: { type: 'string' }, config: { type: 'object' } });
    doc.setField(['jobs', 'build', 'steps', 0, 'with', 'prompt'], '${{ inputs.config.inputs.task }} ${{ inputs.task }}');
    doc.renameEntry(['on', 'workflow_call', 'inputs', 'task'], 'request');
    expect(doc.getSnapshot().workflow!.jobs.build.steps![0].with!.prompt).toBe('${{ inputs.config.inputs.task }} ${{ inputs.request }}');
    expect(references('${{ inputs.config.needs.build.outputs.x }}')).toEqual([expect.objectContaining({ scope: 'inputs', id: 'config' })]);
  });
  it('preserves literal defaults, metadata, shell, timeout and imported fields during reference edits', () => {
    const text = '${{ inputs.task }}';
    const doc = new WorkflowDocument({ source });
    doc.setField(['on', 'workflow_call', 'inputs'], { task: { type: 'string', default: text }, untouched: { type: 'string', default: '${{ inputs.missing }}' } });
    doc.setField(['name'], text);
    doc.setField(['jobs', 'build', 'name'], text);
    doc.setField(['jobs', 'build', 'steps', 1], { name: text, shell: text, run: 'echo okay', timeout: '${{ inputs.missing }}' });
    doc.setField(['imported'], { value: text });
    const entry = ['on', 'workflow_call', 'inputs', 'task'];
    expect(doc.entryDeletionImpact(entry)).toEqual([['jobs', 'build', 'steps', 0, 'with', 'prompt']]);
    expect(doc.getSnapshot().diagnostics.filter(d => d.code === 'expression-reference')).toEqual([]);
    doc.renameEntry(entry, 'request');
    const workflow = doc.getSnapshot().workflow!;
    expect(workflow.on!.workflow_call).toMatchObject({ inputs: { request: { default: text } } });
    expect(workflow.name).toBe(text); expect(workflow.jobs.build.name).toBe(text);
    expect(workflow.jobs.build.steps![1]).toMatchObject({ name: text, shell: text, timeout: '${{ inputs.missing }}' });
    expect(workflow.imported).toEqual({ value: text });
    expect(workflow.jobs.build.steps![0].with!.prompt).toContain('inputs.request');
  });
  it('rewrites recursively rendered mappings, command fields and callable output values', () => {
    const doc = new WorkflowDocument({ source });
    const text = '${{ inputs.task }}';
    doc.setField(['on', 'workflow_call'], { inputs: { task: { type: 'string' } }, outputs: { result: { value: text } } });
    doc.setField(['jobs', 'build', 'steps', 0, 'with', 'output'], { schema: { description: text } });
    doc.setField(['jobs', 'build', 'steps', 1], { shell: 'sh', run: `echo ${text}`, 'working-directory': text });
    doc.setField(['jobs', 'call'], { uses: 'workflows/child.yml', with: { object: { list: [text] } }, secrets: { token: text } });
    doc.renameEntry(['on', 'workflow_call', 'inputs', 'task'], 'request');
    const workflow = doc.getSnapshot().workflow!;
    expect(workflow.on!.workflow_call).toMatchObject({ outputs: { result: { value: '${{ inputs.request }}' } } });
    expect(workflow.jobs.build.steps![0].with!.output).toEqual({ schema: { description: '${{ inputs.request }}' } });
    expect(workflow.jobs.build.steps![1]).toMatchObject({ run: 'echo ${{ inputs.request }}', 'working-directory': '${{ inputs.request }}' });
    expect(workflow.jobs.call.with).toEqual({ object: { list: ['${{ inputs.request }}'] } });
    expect(workflow.jobs.call.secrets).toEqual({ token: '${{ inputs.request }}' });
    doc.deleteEntry(['on', 'workflow_call', 'inputs', 'request'], true);
    expect(doc.getSnapshot().diagnostics.filter(d => d.code === 'expression-reference').map(d => d.path)).toEqual(expect.arrayContaining([
      ['jobs', 'call', 'with', 'object', 'list', 0], ['jobs', 'call', 'secrets', 'token'], ['on', 'workflow_call', 'outputs', 'result', 'value'],
    ]));
  });
  it('requires confirmation and diagnoses dangling expressions', () => {
    const doc = new WorkflowDocument({ source }); expect(doc.deletionImpact('build').length).toBe(2);
    expect(() => doc.deleteJob('build')).toThrow('confirmation'); doc.deleteJob('build', true);
    expect(doc.getSnapshot().workflow!.jobs.test.needs).toEqual([]);
    expect(doc.getSnapshot().diagnostics.some(d => d.code === 'expression-reference')).toBe(true);
  });
  it('rejects duplicate, self and cyclic edges', () => {
    const doc = new WorkflowDocument({ source });
    expect(() => doc.connect('build', 'test')).toThrow('duplicate');
    expect(() => doc.connect('build', 'build')).toThrow('Self');
    expect(() => doc.connect('test', 'build')).toThrow('cycle');
    expect(doc.getSnapshot().source).toBe(source);
  });
  it('groups consecutive YAML typing while keeping visual edits separate', () => {
    const doc = new WorkflowDocument({ source });
    doc.setSource('', 'yaml'); doc.setSource('jobs: [broken', 'yaml');
    doc.undo(); expect(doc.getSnapshot().source).toBe(source);
    doc.setField(['name'], 'Visual');
    const visual = doc.getSnapshot().source;
    doc.setSource('jobs: {}', 'yaml'); doc.undo(); expect(doc.getSnapshot().source).toBe(visual);
    doc.undo(); expect(doc.getSnapshot().source).toBe(source);
  });
  it('retains stale graph, suspends mutations and recovers across shared undo', () => {
    const doc = new WorkflowDocument({ source }); doc.setField(['name'], 'Visual');
    const visual = doc.getSnapshot().source; doc.setSource('jobs: [broken');
    expect(doc.getSnapshot()).toMatchObject({ stale: true, source: 'jobs: [broken', workflow: undefined, previewWorkflow: { name: 'Visual' } });
    expect(() => doc.addJob()).toThrow('suspended'); doc.undo(); expect(doc.getSnapshot().source).toBe(visual);
    doc.undo(); expect(doc.getSnapshot().source).toBe(source); doc.redo(); expect(doc.getSnapshot().source).toBe(visual);
    doc.setSource(source); expect(doc.getSnapshot().stale).toBe(false);
  });
  it('duplicates nodes without losing comments and gives new steps unique IDs', () => {
    const doc = new WorkflowDocument({ source }); doc.duplicateStep('build', 0); doc.addStep('build');
    const ids = doc.getSnapshot().workflow!.jobs.build.steps!.map(s => s.id);
    expect(new Set(ids).size).toBe(ids.length); expect(doc.getSnapshot().source).toContain('# prompt comment');
    expect(doc.duplicateJob('build')).toBe('build_copy');
  });
  it('keeps layout out of source and allows read-only navigation', () => {
    const doc = new WorkflowDocument({ source }, true); const changed = vi.fn(); doc.update({ onLayoutChange: changed });
    doc.setLayout({ positions: { build: { x: 10, y: 20 } }, collapsed: {} }); expect(changed).toHaveBeenCalledOnce();
    doc.setSource('no'); doc.undo(); expect(() => doc.addJob()).toThrow('read-only'); expect(doc.getSnapshot().source).toBe(source);
  });
  it('reports save failures and accepts drafts', async () => {
    const doc = new WorkflowDocument({ source: 'bad: [', onSave: async s => { expect(s.stale).toBe(true); throw new Error('disk full'); } });
    await doc.save(); expect(doc.getSnapshot().saveError).toContain('disk full'); expect(doc.getSnapshot().saving).toBe(false);
  });
  it('ignores stale asynchronous validation and exposes failures', async () => {
    const responses: ((value: []) => void)[] = [];
    const doc = new WorkflowDocument({ source, validate: () => new Promise(resolve => responses.push(resolve)) });
    doc.start(); doc.setSource('jobs: {}'); responses[0]([]); await Promise.resolve();
    expect(doc.getSnapshot().validating).toBe(true); responses[1]([]); await Promise.resolve(); expect(doc.getSnapshot().validating).toBe(false);
    doc.update({ validate: async () => { throw new Error('offline'); } }); await Promise.resolve();
    expect(doc.getSnapshot().diagnostics.some(d => d.code === 'host-validation')).toBe(true);
  });
});

describe('host option updates', () => {
  it('does not restart validation for presentation or equivalent catalogs, and allows a context refresh', async () => {
    const validate = vi.fn(() => []);
    const document = new WorkflowDocument({ source, validate, agents: [{ id: 'claude' }] });
    await document.validate(); expect(validate).toHaveBeenCalledTimes(1);
    document.update({ theme: 'dark' });
    document.update({ agents: [{ id: 'claude' }] });
    expect(validate).toHaveBeenCalledTimes(1);
    document.update({ validationKey: 'updated-policy' });
    expect(validate).toHaveBeenCalledTimes(2);
  });
  for (const readOnly of [false, true]) {
    it(`validates an accepted ${readOnly ? 'viewer' : 'clean editor'} source once with merged context`, async () => {
      const oldValidate = vi.fn(() => []);
      const document = new WorkflowDocument({ source, validate: oldValidate }, readOnly);
      await document.validate();
      const observations: { source: string; key: unknown; agent: unknown; workflow: unknown; signal: AbortSignal }[] = [];
      const validate = vi.fn((snapshot: { source: string }, signal: AbortSignal) => {
        const options = document.getOptions();
        observations.push({ source: snapshot.source, key: options.validationKey, agent: options.agents?.[0].id, workflow: options.workflows?.[0].id, signal });
        return [];
      });
      const incoming = '# incoming\n' + source;
      document.update({ source: incoming, validate, validationKey: 'new policy', agents: [{ id: 'fresh-agent' }], workflows: [{ id: 'fresh.yml' }] });
      expect(oldValidate).toHaveBeenCalledTimes(1); expect(validate).toHaveBeenCalledTimes(1);
      expect(observations[0]).toMatchObject({ source: incoming, key: 'new policy', agent: 'fresh-agent', workflow: 'fresh.yml' });
      expect(observations[0].signal.aborted).toBe(false);
      await Promise.resolve(); expect(document.getSnapshot().validating).toBe(false);
    });
  }
  it('refreshes staged replacement context against the retained local source', () => {
    const observations: { source: string; key: unknown; signal: AbortSignal }[] = [];
    const document = new WorkflowDocument({ source, validate: (snapshot, signal) => {
      observations.push({ source: snapshot.source, key: document.getOptions().validationKey, signal }); return [];
    } });
    document.setField(['name'], 'Protected local');
    const local = document.getSnapshot().source; const oldSignal = observations[0].signal; observations.length = 0;
    const incoming = '# staged\n' + source;
    document.update({ source: incoming, validationKey: 'staged policy', agents: [{ id: 'new-agent' }] });
    expect(document.getSnapshot()).toMatchObject({ source: local, pendingSourceReplacement: incoming });
    expect(observations).toHaveLength(1); expect(observations[0]).toMatchObject({ source: local, key: 'staged policy' });
    expect(oldSignal.aborted).toBe(true); expect(observations[0].signal.aborted).toBe(false);
  });
  it('continues refreshing key, catalog and validator changes without source edits', async () => {
    const validate = vi.fn(() => []); const document = new WorkflowDocument({ source, validate });
    await document.validate();
    document.update({ validationKey: 'new' }); expect(validate).toHaveBeenCalledTimes(2);
    document.update({ agents: [{ id: 'new' }] }); expect(validate).toHaveBeenCalledTimes(3);
    document.update({ workflows: [{ id: 'new.yml' }] }); expect(validate).toHaveBeenCalledTimes(4);
    const replacement = vi.fn(() => []); document.update({ validate: replacement });
    expect(replacement).toHaveBeenCalledTimes(1); expect(document.getSnapshot()).toMatchObject({ source, revision: 0 });
  });
  it('clears catalog warnings when the catalog is removed', async () => {
    const document = new WorkflowDocument({ source, agents: [{ id: 'other' }] });
    await document.validate(); expect(document.getSnapshot().diagnostics.some(d => d.code === 'agent-catalog')).toBe(true);
    document.update({ agents: undefined });
    expect(document.getSnapshot().diagnostics.some(d => d.code === 'agent-catalog')).toBe(false);
  });
});

describe('editing optional null mappings', () => {
  it('materializes null repeat ancestors only on an explicit edit and keeps comments', () => {
    const source = 'jobs:\n  build:\n    repeat: null # keep repeat comment\n    steps: [{argv: [echo]}]\n';
    const document = new WorkflowDocument({ source });
    document.setField(['name'], 'Other edit');
    expect(document.getSnapshot().workflow!.jobs.build.repeat).toBeNull();
    document.setField(['jobs', 'build', 'repeat', 'max-attempts'], 3);
    document.setField(['jobs', 'build', 'repeat', 'until'], 'true');
    expect(document.getSnapshot().workflow!.jobs.build.repeat).toEqual({ 'max-attempts': 3, until: 'true' });
    expect(document.getSnapshot().source).toContain('# keep repeat comment');
    expect(document.getSnapshot().diagnostics.filter(d => d.severity === 'error')).toEqual([]);
    document.undo(); document.undo();
    expect(document.getSnapshot().workflow!.jobs.build.repeat).toBeNull();
  });
});

describe('source cursor context', () => {
  it('locates job keys and step definitions in the original source without editing it', () => {
    const document = new WorkflowDocument({ source });
    const job = document.getSourceRange(['jobs', 'build'])!;
    expect(source.slice(job.from, job.to)).toMatch(/^build:/);
    const step = document.getSourceRange(['jobs', 'build', 'steps', 1])!;
    expect(source.slice(step.from, step.to)).toContain('argv: [ echo, done ]');
    expect(document.getSnapshot().source).toBe(source);
    expect(document.getSourceRange(['jobs', 'missing'])).toBeUndefined();
    document.setSource('jobs: [');
    expect(document.getSourceRange(['jobs', 'build'])).toBeUndefined();
  });
  it('finds the job and step under the YAML cursor, independently of graph selection', () => {
    const document = new WorkflowDocument({ source });
    expect(document.getPathAtOffset(source.indexOf('Hello') + 2)).toEqual(['jobs', 'build', 'steps', 0, 'with', 'prompt']);
    expect(document.getPathAtOffset(source.indexOf('needs.build.outputs') + 4)).toEqual(['jobs', 'test', 'steps', 0, 'argv', 1]);
    expect(document.getPathAtOffset(source.indexOf('Example') + 2)).toEqual(['name']);
  });
});


describe('asynchronous host lifecycle', () => {
  it('does not start validation after source notification disposes the document, and can start again', async () => {
    let armed = false; const signals: AbortSignal[] = [];
    const next = '# next\n' + source;
    const document = new WorkflowDocument({ source, validate: (_snapshot, signal) => { signals.push(signal); return []; }, onChange: snapshot => {
      if (armed && snapshot.source === next) { armed = false; document.destroy(); }
    } });
    await document.validate(); const old = signals[0]; signals.length = 0;
    armed = true; document.setSource(next); await Promise.resolve();
    expect(old.aborted).toBe(true); expect(signals).toHaveLength(0);
    document.start(); await Promise.resolve();
    expect(signals).toHaveLength(1); expect(signals[0].aborted).toBe(false);
    expect(document.getSnapshot().validating).toBe(false);
  });
  it('does not dispatch a controller disposed by its validating notification', async () => {
    let armed = true; let notifications = 0; const validate = vi.fn(() => []);
    const document = new WorkflowDocument({ source, validate, onChange: snapshot => {
      if (armed && snapshot.validating) { armed = false; notifications++; document.destroy(); }
    } });
    await document.validate();
    expect(notifications).toBe(1); expect(validate).not.toHaveBeenCalled();
  });
  it('dispatches only the latest request started during a validating notification', async () => {
    let armed = true;
    const requests: { key: unknown; signal: AbortSignal; finish: (value: []) => void }[] = [];
    const document = new WorkflowDocument({ source, validationKey: 'initial', validate: (_snapshot, signal) => new Promise<[]>(finish => {
      requests.push({ key: document.getOptions().validationKey, signal, finish });
    }), onChange: snapshot => {
      if (armed && snapshot.validating) { armed = false; document.update({ validationKey: 'latest' }); }
    } });
    const obsolete = document.validate();
    expect(requests).toHaveLength(1); expect(requests[0].key).toBe('latest'); expect(requests[0].signal.aborted).toBe(false);
    requests[0].finish([]); await obsolete;
    expect(document.getSnapshot().validating).toBe(false);
  });
  it('retains a newer nested validation started by an aborted request listener', async () => {
    let armed = false; const notifications: { key: unknown; validating: boolean }[] = [];
    const requests: { key: unknown; signal: AbortSignal; finish: (value: import('../src/types').Diagnostic[]) => void }[] = [];
    const document = new WorkflowDocument({ source, validationKey: 'initial', validate: (_snapshot, signal) => new Promise<import('../src/types').Diagnostic[]>(finish => {
      requests.push({ key: document.getOptions().validationKey, signal, finish });
      signal.addEventListener('abort', () => { if (armed) { armed = false; document.update({ validationKey: 'latest' }); } }, { once: true });
    }), onChange: snapshot => { notifications.push({ key: document.getOptions().validationKey, validating: snapshot.validating }); } });
    const initial = document.validate(); notifications.length = 0; armed = true; const obsolete = document.validate();
    expect(requests).toHaveLength(2); expect(requests[0].signal.aborted).toBe(true);
    expect(notifications).toEqual([{ key: 'latest', validating: true }]);
    expect(requests[1].key).toBe('latest'); expect(requests[1].signal.aborted).toBe(false);
    requests[1].finish([{ source: 'host', code: 'latest', message: 'Latest result', severity: 'info', path: [] }]); await obsolete;
    expect(document.getSnapshot().validating).toBe(false);
    expect(document.getSnapshot().diagnostics.some(d => d.code === 'latest')).toBe(true);
    requests[0].finish([{ source: 'host', code: 'old', message: 'Late result', severity: 'error', path: [] }]); await initial;
    expect(document.getSnapshot().diagnostics.some(d => d.code === 'old')).toBe(false);
    expect(document.getSnapshot().diagnostics.some(d => d.code === 'latest')).toBe(true);
  });
  it('aborts superseded validation and ignores late results after destroy', async () => {
    const requests: { signal: AbortSignal; resolve: (value: import('../src/types').Diagnostic[]) => void }[] = [];
    const changed = vi.fn();
    const document = new WorkflowDocument({ source, onChange: changed, validate: (_, signal) => new Promise(resolve => requests.push({ signal, resolve })) });
    document.start();
    document.setField(['name'], 'Updated');
    expect(requests[0].signal.aborted).toBe(true);
    expect(requests[1].signal.aborted).toBe(false);
    requests[0].resolve([{ code: 'obsolete', message: 'Old result', severity: 'error', source: 'host', path: [] }]);
    await Promise.resolve();
    expect(document.getSnapshot().validating).toBe(true);
    expect(document.getSnapshot().diagnostics.some(item => item.code === 'obsolete')).toBe(false);
    document.destroy();
    expect(requests[1].signal.aborted).toBe(true);
    const calls = changed.mock.calls.length;
    const snapshot = document.getSnapshot();
    requests[1].resolve([{ code: 'disposed', message: 'Disposed result', severity: 'error', source: 'host', path: [] }]);
    await Promise.resolve();
    expect(document.getSnapshot()).toBe(snapshot);
    expect(changed).toHaveBeenCalledTimes(calls);
  });
  it('compares exact saved content across edits, undo and host updates', async () => {
    const document = new WorkflowDocument({ source, onSave: () => {} });
    expect(document.getSnapshot().dirty).toBe(true);
    await document.save();
    expect(document.getSnapshot().dirty).toBe(false);
    document.setField(['name'], 'Edited');
    expect(document.getSnapshot().dirty).toBe(true);
    document.undo();
    expect(document.getSnapshot().dirty).toBe(false);
    document.redo();
    expect(document.getSnapshot().dirty).toBe(true);
    document.update({ source: 'name: Incoming\njobs: {}' });
    document.resolveSourceReplacement('use-incoming');
    expect(document.getSnapshot().dirty).toBe(true);
    document.undo(); document.undo();
    expect(document.getSnapshot().dirty).toBe(false);
    document.update({ source: 'jobs: [' });
    document.resolveSourceReplacement('use-incoming');
    expect(document.getSnapshot().dirty).toBe(true);
    await document.save();
    expect(document.getSnapshot()).toMatchObject({ dirty: false, stale: true });
  });
  it('retains the submitted source when edits or inspector drafts arrive during saving', async () => {
    let finish = () => {};
    const onSave = vi.fn((_snapshot: { source: string }) => new Promise<void>(resolve => { finish = resolve; }));
    const document = new WorkflowDocument({ source, onSave });
    const pending = document.save();
    document.setField(['name'], 'New revision');
    await document.save();
    expect(onSave).toHaveBeenCalledTimes(1);
    finish(); await pending;
    expect(document.getSnapshot()).toMatchObject({ dirty: true, saving: false, hasLocalChanges: true });
    expect(onSave.mock.calls[0][0].source).toBe(source);
    document.undo();
    expect(document.getSnapshot()).toMatchObject({ dirty: false, hasLocalChanges: false });
    document.setInspectorDirty(true);
    const next = document.save(); finish(); await next;
    expect(document.getSnapshot().dirty).toBe(true);
    document.setInspectorDirty(false);
    expect(document.getSnapshot().dirty).toBe(false);
  });
  it('pins submitted content before notifying the host and protects it from callback mutations', async () => {
    let changed = false;
    const onSave = vi.fn((snapshot: any) => { snapshot.source = 'callback mutation'; });
    const document = new WorkflowDocument({ source, onSave, onChange: snapshot => {
      if (snapshot.saving && !changed) { changed = true; document.setSource('jobs: ['); }
    } });
    await document.save();
    expect(document.getSnapshot()).toMatchObject({ source: 'jobs: [', dirty: true });
    document.undo();
    expect(document.getSnapshot()).toMatchObject({ source, dirty: false });
  });
  it('ignores save failure for an older revision and allows saving the current draft', async () => {
    let reject: (error: Error) => void = () => {};
    const save = vi.fn(() => new Promise<void>((_, fail) => { reject = fail; }));
    const document = new WorkflowDocument({ source, onSave: save });
    const pending = document.save();
    document.setField(['name'], 'New revision');
    reject(new Error('Old draft failed'));
    await pending;
    expect(document.getSnapshot()).toMatchObject({ saving: false, saveError: undefined });
    document.update({ onSave: async snapshot => { expect(snapshot.workflow?.name).toBe('New revision'); } });
    await document.save();
    expect(document.getSnapshot()).toMatchObject({ saving: false, saveError: undefined });
  });
  it('does not notify a destroyed instance when a pending save fails', async () => {
    let reject: (error: Error) => void = () => {};
    const changed = vi.fn();
    const document = new WorkflowDocument({ source, onChange: changed, onSave: () => new Promise<void>((_, fail) => { reject = fail; }) });
    const pending = document.save();
    document.destroy();
    const snapshot = document.getSnapshot();
    const calls = changed.mock.calls.length;
    reject(new Error('After teardown'));
    await pending;
    expect(document.getSnapshot()).toBe(snapshot);
    expect(changed).toHaveBeenCalledTimes(calls);
  });
});


describe('host source replacement protection', () => {
  it('starts clean independently from saving and protects edits through echoes', () => {
    const doc = new WorkflowDocument({ source });
    expect(doc.getSnapshot()).toMatchObject({ hasLocalChanges: false, dirty: true });
    doc.setField(['name'], 'Local');
    const local = doc.getSnapshot().source;
    doc.update({ source: local });
    expect(doc.getSnapshot()).toMatchObject({ source: local, hasLocalChanges: true, pendingSourceReplacement: undefined });
    // Explicit document calls request a replacement; React separately filters
    // unchanged props before forwarding options to the document.
    doc.update({ source });
    expect(doc.getSnapshot().pendingSourceReplacement).toBe(source);
    doc.resolveSourceReplacement('keep-local');
    const incoming = 'name: Incoming\njobs: {}';
    doc.update({ source: incoming });
    expect(doc.getSnapshot()).toMatchObject({ source: local, pendingSourceReplacement: incoming });
    doc.resolveSourceReplacement('keep-local');
    doc.update({ source: local }); doc.update({ source: incoming });
    expect(doc.getSnapshot()).toMatchObject({ source: local, hasLocalChanges: true, pendingSourceReplacement: undefined });
  });
  for (const clean of [false, true]) {
    it(`honors an explicit initial-source request ${clean ? 'after saving' : 'while protected'}`, async () => {
      const doc = new WorkflowDocument({ source, onSave: () => {} });
      doc.setField(['name'], 'Local'); const local = doc.getSnapshot().source;
      if (clean) await doc.save();
      doc.update({ source });
      expect(doc.getSnapshot()).toMatchObject(clean ? { source, pendingSourceReplacement: undefined } : { source: local, pendingSourceReplacement: source });
    });
  }
  it('honors reused mutable original options without losing the requested source', () => {
    const options = { source }; const doc = new WorkflowDocument(options);
    doc.setField(['name'], 'Local'); const local = doc.getSnapshot().source;
    options.source = 'name: Incoming\njobs: {}'; doc.update(options);
    expect(doc.getSnapshot()).toMatchObject({ source: local, pendingSourceReplacement: options.source });
  });
  for (const saveBeforeResend of [false, true]) {
    it(`reconsiders accepted source after an echo when ${saveBeforeResend ? 'saved clean' : 'locally protected'}`, async () => {
      const accepted = 'name: Accepted\njobs: {}';
      const doc = new WorkflowDocument({ source, onSave: () => {} });
      doc.update({ source: accepted });
      doc.setField(['name'], 'Local');
      const local = doc.getSnapshot().source;
      doc.update({ source: local });
      if (saveBeforeResend) await doc.save();
      doc.update({ source: accepted });
      expect(doc.getSnapshot()).toMatchObject(saveBeforeResend
        ? { source: accepted, hasLocalChanges: false, pendingSourceReplacement: undefined }
        : { source: local, hasLocalChanges: true, pendingSourceReplacement: accepted });
      if (saveBeforeResend) { doc.undo(); expect(doc.getSnapshot().source).toBe(local); }
    });
  }
  for (const editAfterSave of [false, true]) {
    it(`retires declined-source memory after saving${editAfterSave ? ' and another edit' : ''}`, async () => {
      const incoming = 'name: Previously declined\njobs: {}';
      const doc = new WorkflowDocument({ source, onSave: () => {} });
      doc.setField(['name'], 'Local');
      doc.update({ source: incoming }); doc.resolveSourceReplacement('keep-local');
      doc.update({ source: doc.getSnapshot().source });
      await doc.save();
      if (editAfterSave) doc.setField(['name'], 'Another local edit');
      const local = doc.getSnapshot().source;
      doc.update({ source: incoming });
      expect(doc.getSnapshot()).toMatchObject(editAfterSave
        ? { source: local, hasLocalChanges: true, pendingSourceReplacement: incoming }
        : { source: incoming, hasLocalChanges: false, pendingSourceReplacement: undefined });
    });
  }
  for (const sourceEdit of [false, true]) {
    it(`keeps a newer host update sent when ${sourceEdit ? 'source and inspector' : 'only inspector'} drafts are discarded`, () => {
      const first = 'name: Older incoming\njobs: {}';
      const newest = 'name: Newest incoming\njobs: {}';
      let armed = false;
      const doc = new WorkflowDocument({ source, onChange: snapshot => {
        if (armed && snapshot.hasLocalChanges === sourceEdit) { armed = false; doc.update({ source: newest }); }
      } });
      if (sourceEdit) doc.setField(['name'], 'Local source');
      const local = doc.getSnapshot().source;
      const revision = doc.getSnapshot().revision;
      doc.onDiscardInspector(() => doc.setInspectorDirty(false));
      doc.setInspectorDirty(true); doc.update({ source: first });
      armed = true; doc.resolveSourceReplacement('use-incoming');
      expect(armed).toBe(false);
      if (sourceEdit) {
        expect(doc.getSnapshot()).toMatchObject({ source: local, pendingSourceReplacement: newest, revision });
        doc.resolveSourceReplacement('use-incoming');
      }
      expect(doc.getSnapshot()).toMatchObject({ source: newest, pendingSourceReplacement: undefined, hasLocalChanges: false, revision: revision + 1 });
      doc.undo(); expect(doc.getSnapshot().source).toBe(local);
      if (!sourceEdit) expect(doc.getSnapshot().canUndo).toBe(false);
    });
  }
  it('keeps inspector drafts reported by the final discard notification until another choice', () => {
    const incoming = 'name: Incoming\njobs: {}';
    let armed = false;
    const doc = new WorkflowDocument({ source, onChange: snapshot => {
      if (armed && !snapshot.hasLocalChanges) { armed = false; doc.setInspectorDirty(true); }
    } });
    const discard = vi.fn(() => doc.setInspectorDirty(false));
    doc.onDiscardInspector(discard);
    doc.setInspectorDirty(true); doc.update({ source: incoming });
    const before = doc.getSnapshot(); const generation = doc.getInspectorGeneration();
    armed = true; doc.resolveSourceReplacement('use-incoming');
    expect(armed).toBe(false);
    expect(doc.getSnapshot()).toEqual(before);
    expect(doc.getInspectorGeneration()).toBe(generation);
    expect(discard).toHaveBeenCalledTimes(1);
    doc.resolveSourceReplacement('use-incoming');
    expect(discard).toHaveBeenCalledTimes(2);
    expect(doc.getSnapshot()).toMatchObject({ source: incoming, revision: before.revision + 1, hasLocalChanges: false, pendingSourceReplacement: undefined });
    doc.undo(); expect(doc.getSnapshot()).toMatchObject({ source, canUndo: false });
  });
  it('keeps a newer candidate sent directly by a discard callback without accepting the older one', () => {
    const first = 'name: Older incoming\njobs: {}';
    const newest = 'name: Newest incoming\njobs: {}';
    const doc = new WorkflowDocument({ source });
    let armed = true;
    doc.onDiscardInspector(() => {
      if (armed) { armed = false; doc.update({ source: newest }); }
      doc.setInspectorDirty(false);
    });
    doc.setInspectorDirty(true); doc.update({ source: first });
    doc.resolveSourceReplacement('use-incoming');
    expect(doc.getSnapshot()).toMatchObject({ source, revision: 0, pendingSourceReplacement: newest, hasLocalChanges: false });
    doc.resolveSourceReplacement('use-incoming');
    expect(doc.getSnapshot()).toMatchObject({ source: newest, revision: 1, pendingSourceReplacement: undefined });
    doc.undo(); expect(doc.getSnapshot()).toMatchObject({ source, canUndo: false });
  });
  it('accepts clean replacements and viewers immediately', () => {
    for (const readOnly of [false, true]) {
      const doc = new WorkflowDocument({ source }, readOnly);
      doc.update({ source: 'jobs: {}' });
      expect(doc.getSnapshot()).toMatchObject({ source: 'jobs: {}', hasLocalChanges: false, pendingSourceReplacement: undefined });
      doc.undo();
      expect(doc.getSnapshot().source).toBe(readOnly ? 'jobs: {}' : source);
    }
  });
  it('protects inspector text and uses the newest candidate as one undoable edit', () => {
    const doc = new WorkflowDocument({ source });
    const discard = vi.fn(); doc.onDiscardInspector(discard);
    doc.setInspectorDirty(true);
    doc.update({ source: 'jobs: {}' });
    doc.update({ source: '' });
    expect(doc.getSnapshot()).toMatchObject({ hasLocalChanges: true, pendingSourceReplacement: '' });
    doc.resolveSourceReplacement('use-incoming');
    expect(discard).toHaveBeenCalledTimes(1);
    expect(doc.getSnapshot()).toMatchObject({ source: '', hasLocalChanges: false, pendingSourceReplacement: undefined });
    doc.undo(); expect(doc.getSnapshot()).toMatchObject({ source, hasLocalChanges: true });
    doc.redo(); expect(doc.getSnapshot().hasLocalChanges).toBe(false);
  });
  it('does not let old saves override accepted replacements or newer inspector protection', async () => {
    let finish = () => {};
    const doc = new WorkflowDocument({ source, onSave: () => new Promise<void>(resolve => { finish = resolve; }) });
    doc.setField(['name'], 'Submitted');
    const submitted = doc.getSnapshot().source;
    const pending = doc.save();
    doc.update({ source: 'jobs: {}' }); doc.resolveSourceReplacement('use-incoming');
    doc.undo();
    expect(doc.getSnapshot().source).toBe(submitted);
    finish(); await pending;
    expect(doc.getSnapshot()).toMatchObject({ source: submitted, dirty: false, hasLocalChanges: true });
    doc.update({ source: 'name: Newer\njobs: {}' });
    expect(doc.getSnapshot().pendingSourceReplacement).toContain('Newer');
    doc.resolveSourceReplacement('use-incoming');
    const next = doc.save(); doc.setInspectorDirty(true); finish(); await next;
    expect(doc.getSnapshot().hasLocalChanges).toBe(true);
  });
  it('saves current source as the protection baseline and ignores obsolete validation', async () => {
    const responses: ((value: []) => void)[] = [];
    const doc = new WorkflowDocument({ source, onSave: () => {}, validate: () => new Promise<[]>(resolve => responses.push(resolve)) });
    doc.start(); doc.setField(['name'], 'Saved'); await doc.save();
    expect(doc.getSnapshot().hasLocalChanges).toBe(false);
    doc.update({ source: 'jobs: {}' });
    responses[0]([]); await Promise.resolve();
    expect(doc.getSnapshot()).toMatchObject({ source: 'jobs: {}', hasLocalChanges: false, validating: true });
    responses.at(-1)!([]); await Promise.resolve();
    expect(doc.getSnapshot().validating).toBe(false);
  });
});

describe('guided writes and renderer ownership', () => {
  it('preserves owners for argument leaves and result wiring, and invalidates whole step lists', () => {
    const doc = new WorkflowDocument({ source: `jobs: { build: { steps: [ { uses: agent/run, with: { prompt: Hello, agent: claude.yaml } }, { uses: agent/run, with: { prompt: Other, agent: claude.yaml } } ] }, producer: { steps: [ { argv: [ echo, first, second ] } ] } }
` });
    const generation = doc.getInspectorGeneration();
    doc.setField(['jobs', 'build', 'steps', 0, 'with', 'model'], 'Sibling model');
    doc.moveArgument(['jobs', 'producer', 'steps', 0, 'argv'], 1, 2);
    expect(doc.getInspectorGeneration()).toBe(generation);
    const preview = doc.previewJobResult({ target: ['jobs', 'build', 'steps', 0, 'with', 'model'], producer: 'producer', source: { kind: 'step', step: 0, output: 'stdout', name: 'captured' } });
    expect(doc.getInspectorGeneration()).toBe(generation);
    doc.applyJobResult(preview);
    expect(doc.getInspectorGeneration()).toBe(generation);
    expect(doc.getSnapshot().workflow!.jobs.build.needs).toEqual(['producer']);
    expect(doc.getSnapshot().workflow!.jobs.producer.outputs).toEqual({ captured: '${{ steps.step_1.outputs.stdout }}' });
    doc.moveArgument(['jobs', 'build', 'steps'], 1);
    expect(doc.getInspectorGeneration()).toBeGreaterThan(generation);
  });
});

describe('native runtime catalog selection', () => {
  it('refreshes the runtime warning through host metadata without editing source', async () => {
    const document = new WorkflowDocument({ source, agents: [{ id: 'claude-task' }] });
    await document.validate();
    expect(document.getSnapshot().diagnostics.filter(d => d.code === 'agent-catalog')).toHaveLength(1);
    document.update({ agentRuntime: 'claude-task' });
    expect(document.getSnapshot().diagnostics.filter(d => d.code === 'agent-catalog')).toEqual([]);
    document.update({ agentRuntime: 'missing' });
    expect(document.getSnapshot().diagnostics).toContainEqual(expect.objectContaining({ code: 'agent-catalog', message: 'Native runtime missing is unavailable in the host catalog' }));
    document.update({ agentRuntime: undefined, agents: [{ id: 'codex' }] });
    expect(document.getSnapshot().diagnostics.filter(d => d.code === 'agent-catalog')).toEqual([]);
    expect(document.getSnapshot()).toMatchObject({ source, revision: 0 });
  });
});

it('preserves large radix tokens in reusable inputs and callable defaults through unrelated edits', () => {
  for (const token of ['0x20000000000001', '0o400000000000000001']) {
    const source = `on:
  workflow_call:
    inputs:
      config:
        type: object
        default: {count: ${token}}
jobs:
  call:
    uses: workflows/child.yml
    with: {n: ${token}}
`;
    const doc = new WorkflowDocument({source});
    doc.setField(['name'], 'Updated');
    const edited = doc.getSnapshot().source;
    expect(edited.match(new RegExp(token, 'g'))).toHaveLength(2);
    const exact = parseExactYAML(edited).toJS();
    expect(exact.on.workflow_call.inputs.config.default.count).toBe(BigInt(token));
    expect(exact.jobs.call.with.n).toBe(BigInt(token));
    doc.undo(); expect(doc.getSnapshot().source).toBe(source);
    doc.redo(); expect(doc.getSnapshot().source).toBe(edited);
  }
});
