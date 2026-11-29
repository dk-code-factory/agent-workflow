import argparse
from contextlib import chdir, redirect_stdout
import importlib.util
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

SPEC=importlib.util.spec_from_file_location('managed_container',Path(__file__).with_name('codex_managed_container.py'))
CONTAINER=importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(CONTAINER)

class ManagedContainerInputs(unittest.TestCase):
    def test_relative_and_absolute_output_share_caller_identity(self):
        with tempfile.TemporaryDirectory(prefix='managed inputs ') as directory:
            root=Path(directory)
            repo=root/'fake repository'; caller=root/'external caller'
            caller.mkdir()
            bridge=repo/'bridge/claude'
            sdk=bridge/'node_modules/@anthropic-ai/claude-agent-sdk'
            sdk.mkdir(parents=True)
            (sdk/'package.json').write_text(json.dumps({'version':'0.3.322'}))
            (bridge/'bridge.mjs').write_text('// mocked bridge input\n')
            fixtures=repo/'scripts/testdata/managed-container'
            fixtures.mkdir(parents=True)
            for name in ('relay.mjs','guardian-fixture.sh'):
                (fixtures/name).write_text('mocked fixture input\n')
            image='sha256:'+'a'*64
            def inspect(argv, **kwargs):
                if argv==['podman','image','inspect',image]:
                    return json.dumps([{'Id':image,'Architecture':'amd64','Os':'linux'}])
                self.assertEqual(argv,['git','rev-parse','HEAD'])
                self.assertEqual(kwargs['cwd'],repo)
                return 'b'*40
            with chdir(caller), patch.object(CONTAINER,'REPO',repo), redirect_stdout(io.StringIO()):
                for relative in (True,False):
                    with self.subTest(relative=relative):
                        output=caller/('relative fixture' if relative else 'absolute fixture')
                        def run(argv, **kwargs):
                            if argv[0]=='go':
                                destination=Path(argv[argv.index('-o')+1])
                                self.assertEqual(destination,output/'context/production-guardian')
                                self.assertEqual(kwargs['cwd'],repo)
                                destination.write_bytes(b'mocked guardian')
                            else:
                                self.assertEqual(argv[0:4],['podman','build','--pull=never','--network=none'])
                                self.assertEqual(Path(argv[-1]),output/'context')
                                self.assertTrue((Path(argv[-1])/'production-guardian').is_file())
                                iid=Path(argv[argv.index('--iidfile')+1])
                                self.assertEqual(iid,output/'image-id')
                                iid.write_text(image)
                        with patch.object(CONTAINER.subprocess,'check_output',side_effect=inspect) as query, patch.object(CONTAINER.subprocess,'run',side_effect=run) as command:
                            CONTAINER.build(argparse.Namespace(output=Path(output.name) if relative else output,base_image=image,manifest=None,runtime='podman'))
                        self.assertEqual(command.call_count,2)
                        self.assertEqual(query.call_count,2)
                        receipt=json.loads((output/'fixture-image.json').read_text())
                        self.assertEqual(receipt['image_id'],image)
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
