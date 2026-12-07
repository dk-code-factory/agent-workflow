import re
import subprocess
import threading
import unittest
from unittest.mock import patch

import native_fake_gateways as gateways


class NativeFakeGatewaysTests(unittest.TestCase):
    def test_partitions_complete_selection_once_and_keeps_go_test_contract(self):
        names = [f'TestSDKManagedCase{index}' for index in range(11)]
        commands = gateways.commands('./pkg/clirunner', names, 3)
        self.assertEqual(len(commands), 3)
        for name in names:
            self.assertEqual(sum(bool(re.fullmatch(command[4], name))
                                 for command in commands), 1)
        for command in commands:
            self.assertEqual(command[:4], ['go', 'test', './pkg/clirunner', '-run'])
            self.assertEqual(command[5:], ['-count=1', '-timeout=10m'])

    def test_processes_overlap_and_failure_does_not_drop_later_groups(self):
        barrier = threading.Barrier(3, timeout=5)
        lock = threading.Lock()
        seen = []

        def execute(command):
            with lock:
                seen.append(command)
                wave = len(seen)
            if wave <= 3:
                barrier.wait()
            return 7 if wave == 1 else 0

        names = [f'TestSDKManagedCase{index}' for index in range(6)]
        with patch.object(gateways, 'discover', return_value=names), \
                patch.object(gateways, 'execute', side_effect=execute):
            self.assertEqual(gateways.run(3), 1)
        self.assertEqual(len(seen), 6)
        self.assertEqual({command[2] for command in seen}, set(gateways.PACKAGES))

    def test_discovery_rejects_duplicates_and_unexpected_output(self):
        for output in ('TestSDKManagedNew\nTestSDKManagedNew\n', 'not a test\n', ''):
            with self.subTest(output=output), \
                    patch.object(gateways.subprocess, 'run',
                                 return_value=subprocess.CompletedProcess([], 0, output)):
                with self.assertRaises(ValueError):
                    gateways.discover('./pkg/clirunner')

    def test_discovery_failure_prevents_dispatch(self):
        with patch.object(gateways, 'discover', side_effect=[['TestSDKManagedNew'],
                          subprocess.CalledProcessError(1, ['go', 'test'])]), \
                patch.object(gateways, 'execute') as execute:
            with self.assertRaises(subprocess.CalledProcessError):
                gateways.run(3)
            execute.assert_not_called()


if __name__ == '__main__':
    unittest.main()
