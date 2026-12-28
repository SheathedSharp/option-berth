"""Naming contracts only: reads source; never starts a product process."""
import pathlib
import re
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[1]

class RuntimeNamingContract(unittest.TestCase):
    def test_no_unapproved_retired_identifiers_on_active_surfaces(self):
        from check_runtime_naming import audit
        self.assertEqual(audit(ROOT)["violations"], [])

    def test_kernel_command_tree_replaces_retired_commands(self):
        cmd = ROOT / "engine/internal/cmd"
        source = (cmd / "kernel_cmd.go").read_text()
        self.assertRegex(source, r'Use:\s*"kernel"')
        self.assertRegex(source, r'Use:\s*"run"')
        self.assertIn("rootCmd.AddCommand(kernelCmd)", source)

    def test_kernel_server_uses_v5_protocol(self):
        source = (ROOT / "engine/internal/kernel/server.go").read_text()
        self.assertIn("type Server struct", source)
        self.assertIn("const ProtocolVersion", source)

    def test_new_endpoint_and_configuration_contract(self):
        paths = (ROOT / "engine/internal/paths/paths.go").read_text()
        for name in ["kernel.sock", "kernel.lock", "BERTH_KERNEL_SOCKET"]:
            self.assertIn('"' + name + '"', paths)

    def test_doctor_public_identifiers_are_v5_kernel(self):
        source = (ROOT / "engine/internal/doctor/doctor.go").read_text()
        self.assertIn('"listener_observation"', source)
        self.assertIn('"kernel_reachable"', source)

if __name__ == "__main__":
    unittest.main()
