"""Packaging control-flow tests; no compiler, network or signing identity needed."""

import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


class BuildDMGTests(unittest.TestCase):
    def run_build(self, failure):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            shutil.copy2(Path(__file__).resolve().parents[1] / "build_dmg.sh", root)
            (root / "scripts").mkdir()
            (root / "docs").mkdir()
            (root / "docs/deltachat-thirdparty.txt").write_text("Notice")
            (root / "scripts/install-deltachat.py").write_text(
                "import pathlib, sys\n"
                "pathlib.Path(sys.argv[-1]).write_text('engine')\n"
            )
            tools = root / "tools"
            tools.mkdir()
            stubs = {
                "wails": """
mkdir -p build/bin/Loom.app/Contents/MacOS
touch build/bin/Loom.app/Contents/MacOS/Loom
chmod +x build/bin/Loom.app/Contents/MacOS/Loom
case "$TEST_FAILURE" in
  cstemp)
    touch build/bin/Loom.app/Contents/MacOS/Loom.cstemp
    echo 'ERROR codesign failed: exit status 1'
    echo 'In subcomponent: build/bin/Loom.app/Contents/MacOS/Loom.cstemp'
    exit 7 ;;
  compile) echo 'compilation failed'; exit 8 ;;
  signature) echo 'ERROR codesign failed: invalid identity'; exit 9 ;;
esac
""",
                "codesign": """
test ! -e build/bin/Loom.app/Contents/MacOS/Loom.cstemp
echo "$*" >> signed
""",
                "hdiutil": 'touch Loom.dmg\n',
            }
            for name, body in stubs.items():
                tool = tools / name
                tool.write_text("#!/bin/bash\nset -eu\n" + body)
                tool.chmod(0o755)
            env = dict(os.environ, PATH=f"{tools}:{os.environ['PATH']}", TEST_FAILURE=failure)
            result = subprocess.run(
                ["bash", "build_dmg.sh", "arm64"],
                cwd=root, env=env, capture_output=True, text=True,
            )
            return result, (root / "Loom.dmg").exists(), (
                (root / "signed").read_text() if (root / "signed").exists() else ""
            )

    def test_normal_build(self):
        result, dmg, signatures = self.run_build("")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertTrue(dmg)
        self.assertIn("--verify --deep --strict", signatures)

    def test_recovers_only_temporary_signature_failure(self):
        result, dmg, signatures = self.run_build("cstemp")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertTrue(dmg)
        self.assertIn("--force --sign - build/bin/Loom.app", signatures)

    def test_compilation_and_other_signing_failures_stay_fatal(self):
        for failure, status in [("compile", 8), ("signature", 9)]:
            with self.subTest(failure=failure):
                result, dmg, signatures = self.run_build(failure)
                self.assertEqual(result.returncode, status)
                self.assertFalse(dmg)
                self.assertEqual(signatures, "")


if __name__ == "__main__":
    unittest.main()
