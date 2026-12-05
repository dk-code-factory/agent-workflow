import argparse
from contextlib import chdir, contextmanager, redirect_stdout
import importlib.util
import io
from itertools import product
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

SPEC=importlib.util.spec_from_file_location('managed_container',Path(__file__).with_name('codex_managed_container.py'))
CONTAINER=importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(CONTAINER)

@contextmanager
def umask(value):
    original = os.umask(value)
    try:
        yield
    finally:
        os.umask(original)

class ManagedContainerInputs(unittest.TestCase):
    def test_relative_and_absolute_output_share_caller_identity(self):
        with tempfile.TemporaryDirectory(prefix='managed inputs ') as directory:
            root=Path(directory).resolve()
            repo=root/'fake repository'; caller=root/'external caller'
            caller.mkdir()
            bridge=repo/'bridge/claude'
            sdk=bridge/'node_modules/@anthropic-ai/claude-agent-sdk'
            sdk.mkdir(parents=True)
            (sdk/'package.json').write_text(json.dumps({'version':'0.3.332'}))
            (bridge/'bridge.mjs').write_text('// mocked bridge input\n')
            fixtures=repo/'scripts/testdata/managed-container'
            fixtures.mkdir(parents=True)
            for name in ('relay.mjs','guardian-fixture.sh'):
                (fixtures/name).write_text('mocked fixture input\n')
            profile=json.loads((CONTAINER.REPO/'patches/codex/profile.json').read_text())
            (repo/'patches/codex').mkdir(parents=True); (repo/'patches/codex/profile.json').write_text(json.dumps(profile))
            binary=root/'mocked native'; binary.write_bytes(b'mocked native input')
            inputs={name:profile[name] for name in ('upstream_sha','patch_sha256','recipe_sha256','protocol','rust_toolchain','offline_wrapper_sha256')}
            inputs['target']='x86_64-unknown-linux-gnu'
            manifest=dict(binary_path=str(binary),binary_bytes=binary.stat().st_size,binary_sha256=CONTAINER.digest(binary),source_sha256=profile['source_sha256'],inputs=inputs,build_id=CONTAINER.hashlib.sha256(json.dumps(inputs,sort_keys=True,separators=(',',':')).encode()).hexdigest())
            manifest_path=root/'manifest.json'; manifest_path.write_text(json.dumps(manifest))
            image='sha256:'+'a'*64
            def inspect(argv, **kwargs):
                if argv==[backend,'image','inspect',image]:
                    return json.dumps([{'Id':image,'Architecture':'amd64','Os':'linux'}])
                self.assertEqual(argv,['git','rev-parse','HEAD'])
                self.assertEqual(kwargs['cwd'],repo)
                return 'b'*40
            with chdir(caller), patch.object(CONTAINER,'REPO',repo), redirect_stdout(io.StringIO()):
                for backend,native,relative,mask in product(('docker','podman'),(False,True),(True,False),(0o022,0o077)):
                    with self.subTest(backend=backend,native=native,relative=relative,umask=mask), umask(mask):
                        output=caller/f'{backend} native={native} relative={relative} umask={mask} fixture'
                        def run(argv, **kwargs):
                            if argv[0]=='go':
                                destination=Path(argv[argv.index('-o')+1])
                                self.assertEqual(destination,output/'context/production-guardian')
                                self.assertEqual(kwargs['cwd'],repo)
                                destination.write_bytes(b'mocked guardian')
                            else:
                                self.assertEqual(argv[0:4],[backend,'build','--pull=false' if backend=='docker' else '--pull=never','--network=none'])
                                context=Path(argv[-1]); primary=context==output/'context'
                                self.assertIn(context,[output/'context']+([output/'aliased-native',output/'wrong-build-label'] if native else []))
                                self.assertEqual((context/'Dockerfile').read_text().splitlines()[0],'FROM '+(image if primary else 'sha256:'+'b'*64))
                                if primary:
                                    for name,mode in [('production-guardian',0o755),('relay.mjs',0o644),('guardian-fixture.sh',0o755),('bridge/bridge.mjs',0o644)]:
                                        self.assertEqual((context/name).stat().st_mode & 0o777,mode)
                                    self.assertIn('agent-workflow.codex-cli="'+('0.167.1' if native else '0.172.0')+'"', (context/'Dockerfile').read_text())
                                    self.assertIn('agent-workflow.claude-sdk="0.3.332"', (context/'Dockerfile').read_text())
                                self.assertTrue((output/'context/production-guardian').is_file())
                                iid=Path(argv[argv.index('--iidfile')+1])
                                self.assertEqual(iid,(output if primary else context)/'image-id')
                                iid.write_text('sha256:'+{'context':'b','aliased-native':'c','wrong-build-label':'d'}[context.name]*64)
                        with patch.object(CONTAINER.subprocess,'check_output',side_effect=inspect) as query, patch.object(CONTAINER.subprocess,'run',side_effect=run) as command:
                            CONTAINER.build(argparse.Namespace(output=Path(output.name) if relative else output,base_image=image,manifest=manifest_path if native else None,runtime=backend))
                        self.assertEqual(command.call_count,4 if native else 2)
                        self.assertEqual(query.call_count,2)
                        receipt=json.loads((output/'fixture-image.json').read_text())
                        self.assertEqual(receipt['image_id'],'sha256:'+'b'*64)
                        self.assertEqual(receipt['kind'],'both-native' if native else 'SDK-only')
                        self.assertEqual(receipt['negative_images'],{name:'sha256:'+letter*64 for name,letter in [('aliased-native','c'),('wrong-build-label','d')]} if native else {})
                        self.assertEqual(receipt['native_manifest_sha256'],CONTAINER.digest(manifest_path) if native else None)
                        self.assertEqual(receipt['guardian_sha256'],CONTAINER.digest(output/'context/production-guardian'))

    def test_existing_symlink_output_is_preserved(self):
        with tempfile.TemporaryDirectory() as directory, patch.object(CONTAINER.subprocess,'check_output') as runtime:
            root=Path(directory)
            for present in (True,False):
                with self.subTest(target_exists=present):
                    target=root/('present' if present else 'missing')
                    if present:
                        target.mkdir()
                    output=root/('present-link' if present else 'dangling-link')
                    output.symlink_to(target,target_is_directory=True)
                    with self.assertRaisesRegex(ValueError,'new owned output'):
                        CONTAINER.build(argparse.Namespace(output=output,base_image='sha256:'+'a'*64,manifest=None))
                    self.assertTrue(output.is_symlink())
            runtime.assert_not_called()

    def test_unpinned_base_rejected_before_output_or_runtime(self):
        with tempfile.TemporaryDirectory() as directory, patch.object(CONTAINER.subprocess,'check_output') as runtime:
            root=Path(directory)
            for image in ('node:latest','sha256:abc','sha256:'+'A'*64):
                with self.assertRaisesRegex(ValueError,'full local image ID'):
                    CONTAINER.build(argparse.Namespace(output=root/'output',base_image=image,manifest=None))
            self.assertFalse((root/'output').exists())
            runtime.assert_not_called()

    def test_preexisting_output_is_preserved(self):
        with tempfile.TemporaryDirectory() as directory, patch.object(CONTAINER.subprocess,'check_output') as runtime:
            root=Path(directory)
            (root/'preserve').write_text('unrelated')
            with self.assertRaisesRegex(ValueError,'new owned output'):
                CONTAINER.build(argparse.Namespace(output=root,base_image='sha256:'+'a'*64,manifest=None))
            self.assertEqual((root/'preserve').read_text(),'unrelated')
            runtime.assert_not_called()
