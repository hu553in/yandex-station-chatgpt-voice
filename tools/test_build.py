import os
import shutil
import stat
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path


def _write_executable(path: Path, body: str) -> None:
    path.write_text(body, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR)


class BuildTests(unittest.TestCase):
    def test_whitespace_path_fails_before_tool_lookup(self):
        with tempfile.TemporaryDirectory() as directory:
            script = Path(directory) / "checkout with spaces/tools/build-arm.sh"
            script.parent.mkdir(parents=True)
            shutil.copyfile(Path(__file__).with_name("build-arm.sh"), script)
            result = subprocess.run(  # noqa: S603 - local test fixture with fixed tool argv
                ["sh", str(script)],  # noqa: S607 - fixed local shell fixture
                env={**os.environ, "GO": "station-test-missing-go-command"},
                capture_output=True,
                text=True,
                timeout=5,
                check=False,
            )
        self.assertEqual(result.returncode, 2)
        self.assertEqual(
            result.stderr, "Build path must not contain whitespace (Opus/libtool limitation).\n"
        )

    def test_rejects_unexpected_arguments(self):
        script = Path(__file__).with_name("build-arm.sh")
        result = subprocess.run(  # noqa: S603 - local test fixture with fixed tool argv
            ["sh", str(script), "extra"],  # noqa: S607 - fixed local shell fixture
            capture_output=True,
            text=True,
            timeout=5,
            check=False,
        )
        self.assertEqual(result.returncode, 2)
        self.assertEqual(result.stderr, "Usage: sh tools/build-arm.sh\n")

    def test_corrupt_download_does_not_populate_cache_and_bad_cache_reports_path(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "station"
            script = root / "tools/build-arm.sh"
            script.parent.mkdir(parents=True)
            shutil.copyfile(Path(__file__).with_name("build-arm.sh"), script)
            fake_bin = Path(directory) / "bin"
            fake_bin.mkdir()
            _write_executable(
                fake_bin / "uv",
                '#!/bin/sh\nmkdir -p "$UV_PROJECT_ENVIRONMENT/bin"\n'
                "cat > \"$UV_PROJECT_ENVIRONMENT/bin/python\" <<'EOF'\n"
                "#!/bin/sh\n"
                'if [ "$1" = "-m" ] && [ "$2" = "ziglang" ] && [ "$3" = "version" ]; then\n'
                '  printf "0.17.1\\n"\n'
                "  exit 0\n"
                "fi\n"
                "exit 1\n"
                "EOF\n"
                'chmod +x "$UV_PROJECT_ENVIRONMENT/bin/python"\n',
            )
            _write_executable(
                fake_bin / "curl",
                '#!/bin/sh\nout=""\nwhile [ "$#" -gt 0 ]; do\n'
                '  if [ "$1" = "--output" ]; then out="$2"; shift 2; continue; fi\n'
                '  shift\ndone\nprintf "corrupt" > "$out"\n',
            )
            for tool in ("go", "make", "pkg-config", "tar"):
                _write_executable(fake_bin / tool, "#!/bin/sh\nexit 0\n")

            env = {
                **os.environ,
                "PATH": f"{fake_bin}:{os.environ.get('PATH', '')}",
                "GO": str(fake_bin / "go"),
                "UV": str(fake_bin / "uv"),
                "PYTHON": sys.executable,
                "MAKE": str(fake_bin / "make"),
            }
            cache_archive = root / ".cache/arm-opus/opus-1.6.1.tar.gz"

            # Corrupt download must fail before moving into persistent cache.
            bad_dl = subprocess.run(  # noqa: S603 - isolated fixture script
                ["sh", str(script)],  # noqa: S607 - fixed shell binary
                env=env,
                capture_output=True,
                text=True,
                timeout=10,
                check=False,
            )
            self.assertNotEqual(bad_dl.returncode, 0)
            self.assertIn("Opus archive checksum mismatch", bad_dl.stderr)
            self.assertFalse(cache_archive.exists())

            # Pre-existing corrupt cached archive must fail and print its exact path.
            cache_archive.parent.mkdir(parents=True, exist_ok=True)
            cache_archive.write_bytes(b"corrupt-cache")
            bad_cache = subprocess.run(  # noqa: S603 - isolated fixture script
                ["sh", str(script)],  # noqa: S607 - fixed shell binary
                env=env,
                capture_output=True,
                text=True,
                timeout=10,
                check=False,
            )
            self.assertNotEqual(bad_cache.returncode, 0)
            self.assertIn(str(cache_archive), bad_cache.stderr)
