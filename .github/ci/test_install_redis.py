import importlib.util
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import yaml


SPEC = importlib.util.spec_from_file_location('install_redis', Path(__file__).with_name('install_redis.py'))
installer = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(installer)


class RedisInstallerTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.github_path = self.root / 'github-path'
        self.commands = []
        self.fail_copy = False
        self.version = 'Redis server v=7.4.12 fixture'
        env = patch.dict(os.environ, {
            'GITHUB_ACTIONS': 'true', 'RUNNER_TEMP': str(self.root),
            'GITHUB_PATH': str(self.github_path),
        })
        env.start()
        self.addCleanup(env.stop)
        mock_command = patch.object(installer, 'command', side_effect=self.command)
        mock_command.start()
        self.addCleanup(mock_command.stop)
        probe = patch.object(installer.subprocess, 'run',
                             return_value=subprocess.CompletedProcess([], 0))
        self.probe = probe.start()
        self.addCleanup(probe.stop)

    def command(self, args):
        self.commands.append(args)
        if args[:2] == ['docker', 'create']:
            return 'fixture-container'
        if args[:2] == ['docker', 'cp']:
            if self.fail_copy:
                raise subprocess.CalledProcessError(1, args)
            if args[2].endswith(':/lib/.'):
                (Path(args[3]) / 'ld-musl-x86_64.so.1').touch()
        if args[-1] == '--version':
            return self.version
        return ''

    def test_reuses_service_image_and_removes_extraction_volume(self):
        root = installer.install()
        self.assertIn(['docker', 'create', '--network', 'none', installer.IMAGE], self.commands)
        self.assertIn(['docker', 'rm', '-v', 'fixture-container'], self.commands)
        self.assertFalse(any(args[:2] == ['docker', 'pull'] for args in self.commands))
        self.assertEqual(self.github_path.read_text(), str(root / 'bin') + '\n')
        wrapper = root / 'bin/redis-server'
        self.assertTrue(os.access(wrapper, os.X_OK))
        self.assertIn('exec "$root/lib/ld-musl-x86_64.so.1"', wrapper.read_text())

    def test_missing_image_is_pulled_by_digest(self):
        self.probe.return_value.returncode = 1
        installer.install()
        self.assertEqual(self.commands[0], ['docker', 'pull', installer.IMAGE])

    def test_failed_copy_cleans_container_volume_and_partial_install(self):
        self.fail_copy = True
        with self.assertRaises(subprocess.CalledProcessError):
            installer.install()
        self.assertIn(['docker', 'rm', '-v', 'fixture-container'], self.commands)
        self.assertFalse(self.github_path.exists())
        self.assertEqual(list(self.root.glob('ci-redis-*')), [])

    def test_wrong_version_cannot_publish_a_broken_install(self):
        self.version = 'unexpected executable'
        with self.assertRaisesRegex(RuntimeError, 'Unexpected Redis'):
            installer.install()
        self.assertFalse(self.github_path.exists())
        self.assertEqual(list(self.root.glob('ci-redis-*')), [])

    def test_requires_ci_environment(self):
        with patch.dict(os.environ, {'GITHUB_ACTIONS': 'false'}):
            with self.assertRaisesRegex(RuntimeError, 'CI-only'):
                installer.install()
        self.probe.assert_not_called()

    def test_integration_service_uses_the_same_immutable_image(self):
        repo = Path(__file__).resolve().parents[2]
        workflow = yaml.safe_load((repo / '.github/workflows/backend-ci.yml').read_text())
        self.assertEqual(workflow['jobs']['integration-shard']['services']['redis']['image'], installer.IMAGE)
        for job in ('unit-test', 'integration-shard'):
            steps = workflow['jobs'][job]['steps']
            step = next(s for s in steps if s.get('name', '').startswith('Install Redis'))
            self.assertEqual(step['run'], 'python3 .github/ci/install_redis.py')


if __name__ == '__main__':
    unittest.main()
