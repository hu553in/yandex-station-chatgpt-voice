import os
import subprocess  # nosec B404 # fixed local test invocation and no shell=True
import tempfile
import unittest
from pathlib import Path

ADAPTER = Path(__file__).with_name("station-ssh.sh")
SERIAL = "192.0.2.1:5555"


class StationSSHTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        fake_ssh = self.root / "ssh"
        fake_ssh.write_text(
            "#!/bin/sh\n"
            'printf "%s\\n" "$@" >> "$TRACE"\n'
            'for argument do last=$argument; done\n'
            'case "$last" in\n'
            '  "id -u") echo "$REMOTE_UID";;\n'
            '  *"cat >"*) cat > "$TRANSFER";;\n'
            '  *" cat "*) cat "$TRANSFER";;\n'
            '  *) printf "%s\\n" "$last";;\n'
            "esac\n"
        )
        fake_ssh.chmod(0o700)
        self.trace = self.root / "ssh-argv"
        self.transfer = self.root / "transfer"
        self.env = {
            **os.environ,
            "PATH": str(self.root) + os.pathsep + os.defpath,
            "STATION_SSH": "mini-test",
            "TRACE": str(self.trace),
            "TRANSFER": str(self.transfer),
            "REMOTE_UID": "0",
        }

    def invoke(self, *arguments):
        return subprocess.run(  # nosec B603 # fixed adapter and local fixture arguments
            ["/bin/sh", str(ADAPTER), "-s", SERIAL, *arguments],
            env=self.env,
            capture_output=True,
            text=True,
            timeout=5,
            check=False,
        )

    def test_selects_an_exact_verified_host_and_requires_root(self):
        result = self.invoke("connect", SERIAL)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.strip(), f"connected to {SERIAL}")
        argv = self.trace.read_text().splitlines()
        self.assertEqual(argv[:3], ["-T", "-S", "none"])
        self.assertIn("StrictHostKeyChecking=yes", argv)
        self.assertIn("HostName=192.0.2.1", argv)
        self.assertIn("ForwardAgent=no", argv)
        self.assertIn("ForwardX11=no", argv)
        self.assertEqual(argv[-2:], ["mini-test", "id -u"])

        self.env["REMOTE_UID"] = "1000"
        self.assertNotEqual(self.invoke("connect", SERIAL).returncode, 0)

    def test_transfers_allowed_files_and_refuses_injected_paths(self):
        original = self.root / "source file"
        received = self.root / "received file"
        original.write_bytes(bytes(range(256)))
        target = "/tmp/voice-script-test"
        for command in (("push", str(original), target), ("pull", target, str(received))):
            result = self.invoke(*command)
            self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(received.read_bytes(), original.read_bytes())

        self.trace.unlink()
        for invalid in ("/etc/shadow", target + "\n' invalid", target + " extra"):
            self.assertNotEqual(self.invoke("push", str(original), invalid).returncode, 0)
        self.assertFalse(self.trace.exists())
