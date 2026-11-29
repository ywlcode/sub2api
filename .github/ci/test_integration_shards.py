from collections import Counter
from contextlib import redirect_stdout
import io
import json
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import go_tests
import integration_shards as ci


class IntegrationShardsTests(unittest.TestCase):
    def test_go_flags_match_the_full_make_target(self):
        command = subprocess.check_output(['make', '-n', '--no-print-directory', 'test-integration',
                                           'TEST_FLAGS=-json -count=1'], cwd=go_tests.BACKEND, text=True)
        self.assertEqual(shlex.split(command), [*ci.GO_TEST, './...'])

    def test_reference_balance_and_dynamic_packages(self):
        h = json.loads(ci.WEIGHTS.read_text())
        packages = h['package_seconds']
        repo = h['split_package']
        focus = sum(h['focus_seconds'].values())
        overhead = packages[repo] - h['top_level_seconds']
        seconds = packages | {repo + '#focus': overhead + focus,
                              repo + '#rest': packages[repo] - focus}
        shards = ci.plan(packages, h)
        self.assertLessEqual(max(map(len, shards)) - min(map(len, shards)), 1)
        self.assertLess(max(sum(seconds[u] for u in units) for units in shards),
                        sum(seconds[u] for units in shards for u in units) / 3 + 1)
        with_new = [*packages, 'new/package']
        discovered = ci.plan(list(reversed(with_new)), h)
        units = [u for shard in discovered for u in shard]
        self.assertEqual(discovered, ci.plan(with_new, h))
        self.assertCountEqual(units, [p for p in with_new if p != repo] + [repo + '#focus', repo + '#rest'])

    def test_real_go_execution_coverage_failures_and_partial_rerun(self):
        with tempfile.TemporaryDirectory() as td, redirect_stdout(io.StringIO()):
            root = Path(td)
            backend = root / 'module'
            repo, plain, empty = (backend / name for name in ('repo', 'plain', 'empty'))
            for package in (repo, plain, empty):
                package.mkdir(parents=True)
                (package / 'pkg.go').write_text('package ' + package.name + '\n')
            (backend / 'go.mod').write_text('module example.org/fixture\n\ngo 1.22\n')
            (repo / 'suite_test.go').write_text('''//go:build integration
package repo
import ("fmt"; "testing")
func TestFocus(t *testing.T) { t.Run("child", func(t *testing.T){}) }
func TestFocusNew(t *testing.T) { t.Skip("fixture") }
func FuzzInputs(f *testing.F) { f.Add(1); f.Fuzz(func(t *testing.T, i int){}) }
func Example() { fmt.Println(42)
// Output: 42
}
''')
            (repo / 'external_test.go').write_text('package repo_test\nimport "testing"\nfunc TestExternal(t *testing.T) {}\n')
            (plain / 'suite_test.go').write_text('package plain\nimport "testing"\nfunc TestOrdinary(t *testing.T) {}\n')
            repo_name = 'example.org/fixture/repo'
            history = {'package_seconds': {repo_name: 10}, 'split_package': repo_name,
                       'top_level_seconds': 8, 'focus_seconds': {'TestFocus': 4, 'TestRemoved': 0}}
            weights = root / 'weights.json'
            weights.write_text(json.dumps(history))
            inputs, merged = root / 'input', root / 'merged'
            key = 'go-integration-shard-'
            env = {'GITHUB_STEP_SUMMARY': '', 'GITHUB_RUN_ATTEMPT': '1', 'EXPECTED_HEAD_SHA': 'abc',
                   'GITHUB_RUN_ID': '123', 'GOWORK': 'off', 'GOPROXY': 'off', 'GOFLAGS': '-p=1'}
            with patch.object(go_tests, 'BACKEND', backend), patch.object(ci, 'WEIGHTS', weights), patch.dict('os.environ', env):
                for shard in range(ci.TOTAL):
                    with patch.object(sys, 'argv', ['go_tests.py', 'integration', '--shard', str(shard), '--total', '3',
                                                    '--output', str(inputs / f'{key}{shard}-1')]):
                        self.assertEqual(go_tests.main(), 0)

                def merge():
                    return ci.merge(inputs, merged, 2, 'abc', '123')

                self.assertEqual(merge(), 0)
                summary = json.loads((merged / 'timings.json').read_text())
                self.assertEqual(summary['coverage'], '3 packages, 6 unique top-level tests (5 in repository)')
                raw = [json.loads(line) for line in (merged / 'integration.jsonl').read_text().splitlines()]
                tests = Counter((e['Test'], e['Action']) for e in raw if 'Test' in e and e['Action'] in ('pass', 'skip'))
                for item in ('TestFocus', 'TestFocus/child', 'TestExternal', 'FuzzInputs', 'FuzzInputs/seed#0', 'Example', 'TestOrdinary'):
                    self.assertEqual(tests[item, 'pass'], 1, item)
                self.assertEqual(tests['TestFocusNew', 'skip'], 1)
                self.assertIn('fixture', (merged / 'integration.log').read_text())
                owner = next(r['shard'] for r in summary['runs'] if r['part'] == 'rest')
                first = inputs / f'{key}{owner}-1'
                second = inputs / f'{key}{owner}-2'
                shutil.copytree(first, second)
                path = second / 'timings.json'
                newer = json.loads(path.read_text())
                newer['attempt'] = '2'
                path.write_text(json.dumps(newer))
                self.assertEqual(merge(), 0)
                self.assertEqual(json.loads((merged / 'timings.json').read_text())['shard_attempts'][str(owner)], 2)
                rest = next(r for r in newer['runs'] if r['part'] == 'rest')
                event = next(e for e in rest['events'] if e.get('Test') == 'TestFocusNew')
                rest['events'].remove(event)
                path.write_text(json.dumps(newer))
                self.assertNotEqual(merge(), 0, 'missing skipped test')
                rest['events'].extend([event, event])
                path.write_text(json.dumps(newer))
                self.assertNotEqual(merge(), 0, 'duplicate test')
                rest['events'].pop()
                rest['exit_code'] = 1
                path.write_text(json.dumps(newer))
                self.assertNotEqual(merge(), 0, 'new failed attempt must not fall back to old success')
                rest['exit_code'] = 0
                newer['head'] = 'different'
                path.write_text(json.dumps(newer))
                self.assertNotEqual(merge(), 0, 'wrong SHA')
                other = (owner + 1) % ci.TOTAL
                (inputs / f'{key}{other}-1').rename(root / 'unavailable')
                self.assertNotEqual(merge(), 0, 'missing shard')
