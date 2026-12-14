import importlib.util
import os
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location('unmanaged_claude', Path(__file__).parents[2] / 'resources/orca/registration/unmanaged_claude.py')
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)


class UnmanagedClaudeTest(unittest.TestCase):
    def test_native_copy_classification_preserves_everything(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as root:
            data = Path(root) / 'data'
            versions = data / 'claude/versions'
            versions.mkdir(parents=True, mode=0o700)
            for directory in (data, data / 'claude', versions):
                directory.chmod(0o700)
            self.assertFalse(module.installed(Path(root), os.getuid(), data, Path(root) / 'orca'))
            binary = versions / '2.1.319'
            binary.write_text('fixture binary\n')
            binary.chmod(0o755)
            self.assertTrue(module.installed(Path(root), os.getuid(), data, Path(root) / 'orca'))
            binary.chmod(0o777)
            self.assertFalse(module.installed(Path(root), os.getuid(), data, Path(root) / 'orca'))
            binary.unlink()
            binary.symlink_to('/usr/bin/true')
            self.assertFalse(module.installed(Path(root), os.getuid(), data, Path(root) / 'orca'))
            self.assertTrue(binary.is_symlink())
            binary.unlink()
            binary = versions / 'unknown'
            binary.write_text('keep\n')
            binary.chmod(0o755)
            self.assertFalse(module.installed(Path(root), os.getuid(), data, Path(root) / 'orca'))
            self.assertEqual(binary.read_text(), 'keep\n')

    def test_orca_runtime_copy_classification_preserves_everything(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as root:
            data, user_data = Path(root) / 'data', Path(root) / 'orca'
            runtimes = user_data / 'agent-runtimes/claude'
            runtimes.mkdir(parents=True, mode=0o700)
            for directory in (user_data, user_data / 'agent-runtimes', runtimes):
                directory.chmod(0o700)

            def classified():
                return module.installed(Path(root), os.getuid(), data, user_data)

            self.assertFalse(classified())
            # Orca stages releases under dot names and drops partial ones; neither is a copy.
            (runtimes / '.staging-2.1.319').mkdir(mode=0o700)
            partial = runtimes / '2.1.318'
            partial.mkdir(mode=0o700)
            self.assertFalse(classified())
            release = runtimes / '2.1.319'
            release.mkdir(mode=0o700)
            binary = release / 'claude'
            binary.write_text('fixture binary\n')
            binary.chmod(0o755)
            self.assertTrue(classified())
            binary.chmod(0o777)
            self.assertFalse(classified())
            binary.chmod(0o755)
            release.chmod(0o777)
            self.assertFalse(classified())
            release.chmod(0o700)
            runtimes.chmod(0o777)
            self.assertFalse(classified())
            runtimes.chmod(0o700)
            binary.unlink()
            binary.symlink_to('/usr/bin/true')
            self.assertFalse(classified())
            self.assertTrue(binary.is_symlink())
            binary.unlink()
            binary.mkdir(mode=0o700)
            self.assertFalse(classified())
            binary.rmdir()
            unknown = runtimes / 'latest'
            unknown.mkdir(mode=0o700)
            (unknown / 'claude').write_text('keep\n')
            (unknown / 'claude').chmod(0o755)
            self.assertFalse(classified())
            self.assertEqual((unknown / 'claude').read_text(), 'keep\n')

    def test_developer_command_that_orca_runs_is_unmanaged_without_the_integration(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as root:
            home = Path(root) / 'home'
            (home / '.local/bin').mkdir(parents=True)

            def classified():
                return module.installed(home, os.getuid(), Path(root) / 'data', Path(root) / 'orca')

            self.assertFalse(classified())
            release = home / '.local/share/claude/versions/2.1.319'
            release.parent.mkdir(parents=True)
            release.write_text('fixture binary\n')
            release.chmod(0o755)
            (home / '.local/bin/claude').symlink_to(release)
            self.assertTrue(classified())
            release.chmod(0o777)
            self.assertFalse(classified())


if __name__ == '__main__':
    unittest.main()
