import copy
import unittest

from refresh_test_timings import refreshed_inventory


class TimingRefreshTests(unittest.TestCase):
    def setUp(self):
        self.inventory = {'packages': {'./pkg/workflows': {'TestOld': 100, 'TestSkipped': 20},
                                      './pkg/prfix': {'TestOther': 4}}, 'sources': {}}
        self.report = {'package': './pkg/workflows', 'platform': 'linux/amd64', 'returncode': 0,
                       'selected': ['TestNew', 'TestSkipped'],
                       'results': {'TestNew': {'action': 'pass', 'elapsed': 7},
                                   'TestSkipped': {'action': 'skip', 'elapsed': 0}}}
        self.discovery = {'./pkg/workflows': ['TestNew', 'TestSkipped']}

    def refresh(self, reports=None):
        return refreshed_inventory(self.inventory, reports or [self.report], self.discovery,
                                   'a' * 40, 'https://github.com/dk-code-factory/agent-workflow/actions/runs/1')

    def test_replaces_obsolete_costs_and_preserves_unmeasured_packages(self):
        before = copy.deepcopy(self.inventory)
        result = self.refresh()
        self.assertEqual(result['packages']['./pkg/workflows'], {'TestNew': 7})
        self.assertEqual(result['packages']['./pkg/prfix'], {'TestOther': 4})
        self.assertEqual(self.inventory, before)
        self.assertEqual(result['sources']['./pkg/workflows']['skipped'], ['TestSkipped'])

    def test_new_skips_have_no_fabricated_measurement(self):
        self.inventory['packages']['./pkg/workflows'] = {}
        self.report['results']['TestNew']['elapsed'] = 0
        result = self.refresh()
        self.assertEqual(result['packages']['./pkg/workflows'], {'TestNew': 0.01})

    def test_rejects_incomplete_overlapping_and_failed_shards(self):
        for mutation in ('missing', 'extra', 'duplicate', 'failed', 'failed-result', 'selected-twice'):
            with self.subTest(mutation=mutation):
                report = copy.deepcopy(self.report)
                discovery = self.discovery
                if mutation == 'missing':
                    discovery = {'./pkg/workflows': [*self.discovery['./pkg/workflows'], 'TestMissing']}
                elif mutation == 'extra':
                    report['results']['TestExtra'] = {'action': 'pass', 'elapsed': 1}
                elif mutation == 'failed':
                    report['returncode'] = 1
                elif mutation == 'failed-result':
                    report['results']['TestNew']['action'] = 'fail'
                elif mutation == 'selected-twice':
                    report['selected'].append('TestNew')
                reports = [report, report] if mutation == 'duplicate' else [report]
                with self.assertRaises(ValueError):
                    refreshed_inventory(self.inventory, reports, discovery, 'a' * 40, 'run')

    def test_rejects_invalid_elapsed_times(self):
        for elapsed in (-1, float('nan'), float('inf'), True, '7', None):
            with self.subTest(elapsed=elapsed):
                self.report['results']['TestNew']['elapsed'] = elapsed
                with self.assertRaises(ValueError):
                    self.refresh()

    def test_retains_the_architecture_of_each_mixed_runner_measurement(self):
        arm = copy.deepcopy(self.report)
        arm['platform'] = 'linux/arm64'
        arm['selected'] = ['TestNew']
        arm['results'].pop('TestSkipped')
        amd = copy.deepcopy(self.report)
        amd['selected'] = ['TestSkipped']
        amd['results'].pop('TestNew')
        source = self.refresh([amd, arm])['sources']['./pkg/workflows']
        self.assertEqual(source['platform'], 'linux/amd64')
        self.assertEqual(source['platform_overrides'], {'TestNew': 'linux/arm64'})
        for platform in (None, '', 'darwin/arm64', 'linux/unknown'):
            with self.subTest(platform=platform):
                arm['platform'] = platform
                with self.assertRaises(ValueError):
                    self.refresh([amd, arm])


if __name__ == '__main__':
    unittest.main()
