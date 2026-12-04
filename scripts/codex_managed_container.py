#!/usr/bin/env python3
"""Build one owned deterministic managed-container fixture from verified inputs.

No provider access, login, pull or publication. The base image must already exist
and be pinned; the resulting immutable local image ID is recorded for conformance.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess

REPO = Path(__file__).resolve().parents[1]

def digest(path):
    with path.open('rb') as stream:
        return hashlib.file_digest(stream, 'sha256').hexdigest()

def build(args):
    output = args.output.absolute()
    if output.exists() or output.is_symlink():
        raise ValueError('container fixture requires a new owned output directory')
    if re.fullmatch(r'sha256:[0-9a-f]{64}', args.base_image) is None:
        raise ValueError('container fixture base requires a full local image ID')
    labels = {'agent-workflow.guardian-protocol':'1','agent-workflow.bridge-protocol':'2','agent-workflow.claude-sdk':'0.3.332','agent-workflow.codex-cli':'0.172.0'}
    manifest = None
    if args.manifest is not None:
        # This fixture executes the independently source-pinned managed build.
        labels['agent-workflow.codex-cli'] = '0.167.1'
        manifest = json.loads(args.manifest.read_text())
        binary = Path(manifest['binary_path'])
        if binary.is_symlink() or not binary.is_file() or binary.stat().st_size != manifest['binary_bytes'] or digest(binary) != manifest['binary_sha256']:
            raise ValueError('container input differs from the immutable native artifact')
        for key in ('build_id', 'source_sha256', 'binary_sha256'):
            if re.fullmatch('[0-9a-f]{64}', manifest[key]) is None:
                raise ValueError('invalid immutable native identity')
        profile = json.loads((REPO / 'patches/codex/profile.json').read_text())
        if manifest['source_sha256'] != profile['source_sha256']:
            raise ValueError('container input source differs from canonical profile')
        expected = {name: profile[name] for name in ('upstream_sha','patch_sha256','recipe_sha256','protocol','rust_toolchain','offline_wrapper_sha256')}
        expected['target'] = 'x86_64-unknown-linux-gnu'
        if manifest['inputs'] != expected:
            raise ValueError('container input tuple differs from canonical profile')
        if manifest['build_id'] != hashlib.sha256(json.dumps(expected,sort_keys=True,separators=(',',':')).encode()).hexdigest():
            raise ValueError('container build identity differs from its immutable inputs')
        labels.update({'agent-workflow.managed-exec-protocol':'1','agent-workflow.managed-build':manifest['build_id'],'agent-workflow.managed-source':manifest['source_sha256'],
                       'agent-workflow.managed-binary':manifest['binary_sha256'],'agent-workflow.managed-binary-bytes':str(manifest['binary_bytes'])})
    metadata = json.loads(subprocess.check_output([args.runtime, 'image', 'inspect', args.base_image], text=True, timeout=30))
    if len(metadata) != 1 or metadata[0]['Id'].removeprefix('sha256:') != args.base_image.removeprefix('sha256:') or metadata[0]['Architecture'] != 'amd64' or metadata[0]['Os'] != 'linux':
        raise ValueError('base image identity/platform differs')
    output.mkdir(mode=0o700)
    context = output / 'context'; context.mkdir()
    if manifest is not None:
        shutil.copyfile(binary, context / 'managed-codex'); (context / 'managed-codex').chmod(0o755)
    shutil.copytree(REPO / 'bridge/claude', context / 'bridge', ignore=shutil.ignore_patterns('*.test.mjs'))
    if not (context / 'bridge/node_modules/@anthropic-ai/claude-agent-sdk/package.json').is_file():
        raise ValueError('locked native SDK dependencies must be installed first')
    sdk = json.loads((context / 'bridge/node_modules/@anthropic-ai/claude-agent-sdk/package.json').read_text())
    if sdk['version'] != '0.3.332':
        raise ValueError('installed SDK differs from locked native version')
    original_bridge_sha = digest(context / 'bridge/bridge.mjs')
    (context / 'bridge/bridge.mjs').rename(context / 'bridge/production-bridge.mjs')
    (context / 'bridge/bridge.mjs').write_text('''// Owned conformance fixture only: preserve the production successful terminal
// while retaining this wrapper to test cancelled cleanup, as the local fixture does.
import {existsSync} from 'node:fs';
if (existsSync('/state/fixture-terminal-wait')) {
  const write=process.stdout.write.bind(process.stdout);
  process.stdout.write=(chunk,...args)=>{
    if (String(chunk).includes('"type":"result"') && String(chunk).includes('"status":"succeeded"')) setInterval(()=>{},1000);
    return write(chunk,...args);
  };
}
await import('./production-bridge.mjs');
''')
    (context / 'bridge/bridge.mjs').chmod(0o644)
    environment = dict(os.environ, CGO_ENABLED='0', GOOS='linux', GOARCH='amd64', GOMAXPROCS='2', GOFLAGS='-p=1 -mod=readonly')
    subprocess.run(['go','build','-trimpath','-o',str(context / 'production-guardian'),'./cmd/agent-workflow-guardian'],cwd=REPO,env=environment,check=True,timeout=120)
    (context / 'production-guardian').chmod(0o755)
    for name in ('relay.mjs','guardian-fixture.sh'):
        shutil.copyfile(REPO / 'scripts/testdata/managed-container' / name, context / name)
    (context / 'guardian-fixture.sh').chmod(0o755)
    (context / 'relay.mjs').chmod(0o644)
    dockerfile = 'FROM ' + args.base_image + '\n'
    dockerfile += '\n'.join('LABEL ' + name + '=' + json.dumps(value) for name,value in labels.items()) + '\n'
    if manifest is not None:
        dockerfile += 'COPY managed-codex /opt/agent-workflow/managed-codex\n'
    dockerfile += 'COPY production-guardian relay.mjs /opt/agent-workflow/fixture/\nCOPY guardian-fixture.sh /usr/local/bin/agent-workflow-guardian\nCOPY bridge /opt/agent-workflow/bridge\nUSER 65532:65532\nWORKDIR /workspace\n'
    (context / 'Dockerfile').write_text(dockerfile)
    pull = '--pull=false' if args.runtime == 'docker' else '--pull=never'
    subprocess.run([args.runtime,'build',pull,'--network=none','--iidfile',str(output / 'image-id'),str(context)],check=True,timeout=300)
    image_id = (output / 'image-id').read_text().strip()
    if re.fullmatch(r'sha256:[0-9a-f]{64}', image_id) is None:
        raise ValueError('runtime returned an invalid immutable fixture image ID')
    negative_images = {}
    if manifest is not None:
        # Derive owned negative controls from the very same immutable image.
        # Only the named path/label differs; no provider, pull or network runs.
        for name,change in {
            'aliased-native':'USER 0:0\nRUN rm /opt/agent-workflow/managed-codex && ln -s /bin/true /opt/agent-workflow/managed-codex\nUSER 65532:65532\n',
            'wrong-build-label':'LABEL agent-workflow.managed-build="' + '0'*64 + '"\n',
        }.items():
            negative = output / name
            negative.mkdir()
            (negative / 'Dockerfile').write_text('FROM ' + image_id + '\n' + change)
            subprocess.run([args.runtime,'build',pull,'--network=none','--iidfile',str(negative / 'image-id'),str(negative)],check=True,timeout=120)
            identity=(negative / 'image-id').read_text().strip()
            if re.fullmatch(r'sha256:[0-9a-f]{64}',identity) is None:
                raise ValueError('invalid owned negative fixture identity')
            negative_images[name]=identity
    receipt = {'schema':1,'image_id':image_id,'base_image':args.base_image,'kind':'both-native' if manifest else 'SDK-only','native_manifest_sha256':digest(args.manifest) if manifest else None,'native_binary_sha256':manifest['binary_sha256'] if manifest else None,'build_id':manifest['build_id'] if manifest else None,'labels':labels,
               'guardian_sha256':digest(context / 'production-guardian'),'relay_sha256':digest(context / 'relay.mjs'),'bridge_sha256':original_bridge_sha,'fixture_bridge_sha256':digest(context / 'bridge/bridge.mjs'),
               'negative_images':negative_images,'source_head':subprocess.check_output(['git','rev-parse','HEAD'],cwd=REPO,text=True).strip(),'executed':False}
    (output / 'fixture-image.json').write_text(json.dumps(receipt,indent=2)+'\n')
    print(json.dumps(receipt,indent=2))

def main():
    parser=argparse.ArgumentParser(description=__doc__)
    mode=parser.add_mutually_exclusive_group(required=True)
    mode.add_argument('--manifest',type=Path)
    mode.add_argument('--sdk-only',action='store_true')
    parser.add_argument('--output',type=Path,required=True)
    parser.add_argument('--base-image',required=True)
    parser.add_argument('--runtime',choices=['podman','docker'],default='podman')
    build(parser.parse_args())

if __name__=='__main__': main()
