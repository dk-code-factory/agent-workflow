import argparse
import importlib.util
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

SPEC=importlib.util.spec_from_file_location('managed_container',Path(__file__).with_name('codex_managed_container.py'))
CONTAINER=importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(CONTAINER)

class ManagedContainerInputs(unittest.TestCase):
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
