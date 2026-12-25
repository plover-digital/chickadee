#!/usr/bin/env python3
import copy
import hashlib
import importlib.util
import json
import pathlib
import tempfile
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[1]


def load(name, path):
    spec = importlib.util.spec_from_file_location(name, ROOT / path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


nss = load('nss', 'guest/refresh-nss-security.py')
runtime = load('runtime', 'guest/refresh-runtime-security.py')
check = load('check', 'scripts/check-runtime-security.py')
metadata = load('metadata', 'scripts/refresh-runtime-metadata.py')


class RuntimeSecurity(unittest.TestCase):
    def test_old_node_inventory_fails(self):
        for actual in [['22.23.3', '24.21.0'], ['22.23.4', '24.22.1', '20.20.2']]:
            with self.assertRaises(ValueError):
                check.require_node_versions(actual)
        check.require_node_versions(['22.23.4', '24.22.1'])

    def test_dotnet_overlay_retains_vulnerable_runtime_fails(self):
        lock = json.loads((ROOT / 'guest/images/github-extra-tools.json').read_text())
        sdks = [t['version'] for t in lock['tools'] if t['name'] == 'dotnet']
        current = ['8.0.32', '9.0.21', '10.0.13']
        check.require_dotnet(sdks, current, lock)
        for actual_sdks, runtimes in [(sdks + ['8.0.425'], current), (sdks, current + ['8.0.31'])]:
            with self.assertRaises(ValueError):
                check.require_dotnet(actual_sdks, runtimes, lock)

    def test_native_cohort_only_existing_members(self):
        policy = json.loads((ROOT / 'guest/images/nss-security.json').read_text())
        for release in policy['releases'].values():
            rows = [{'package': 'libnss3', 'source': 'nss', 'version': 'old', 'status': 'installed'},
                    {'package': 'unrelated', 'source': 'other', 'version': 'exact', 'status': 'installed'}]
            self.assertEqual([e['package'] for e in nss.select(rows, release)], ['libnss3'])
            rows.append({'package': 'unknown-nss-package', 'source': 'nss', 'version': 'old', 'status': 'installed'})
            with self.assertRaises(ValueError):
                nss.select(rows, release)

    def test_authenticated_inputs_reject_old_corruption(self):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            target = root / 'official.tar.gz'
            target.write_bytes(b'fixed official bytes')
            entry = {'filename': target.name, 'sha256': hashlib.sha256(target.read_bytes()).hexdigest()}
            runtime.verify(root, [entry])
            target.write_bytes(b'old official bytes')
            with self.assertRaises(ValueError):
                runtime.verify(root, [entry])
            entry['filename'] = '../outside'
            with self.assertRaises(ValueError):
                runtime.verify(root, [entry])

    def test_effective_inventory_preserves_non_node_exactly(self):
        original = {'default_go': '1.27.3', 'snapshot': 'parent-snapshot', 'tools': [{'name': 'go', 'version': 'exact'}, {'name': 'node', 'version': 'old'}, {'name': 'python', 'version': 'exact'}]}
        before = copy.deepcopy(original)
        nodes = [{'name': 'node', 'version': '22.23.4'}, {'name': 'node', 'version': '24.22.1'}]
        result = metadata.updated_inventory(original, nodes, '24.22.1')
        self.assertEqual(original, before)
        self.assertEqual([t for t in result['tools'] if t['name'] != 'node'], [t for t in before['tools'] if t['name'] != 'node'])
        self.assertEqual(result['snapshot'], 'parent-snapshot')
        check.require_node_versions([t['version'] for t in result['tools'] if t['name'] == 'node'])

    def test_extra_replacement_removes_old_runtime_roots_before_extract(self):
        # Compile and inspect the real function: a nested import used to shadow
        # shutil before the cleanup branch, which pure inventory tests miss.
        module = load('extras', 'guest/install-github-extra-tools.py')
        self.assertNotIn('shutil', module.main.__code__.co_varnames)
        source = (ROOT / 'guest/install-github-extra-tools.py').read_text()
        self.assertLess(source.index('if args.replace_installed:'), source.index("elif tool['name'] == 'dotnet':"))
        for root in ['/usr/share/dotnet', '/opt/firefox', '/opt/rustup']:
            self.assertIn(root, source)

    def test_raw_parent_rejected_matching_baseline_accepted(self):
        parent = load('parent', 'scripts/check-runtime-parent.py')
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            write = lambda name, value: (root / name).write_text(json.dumps(value))
            write('manifest.json', {'os': 'rocky'})
            with self.assertRaises(ValueError):
                parent.validate(root)
            write('manifest.json', {'os': 'ubuntu', 'trust_refresh': 'emudhra-20261021-v1', 'php_security_refresh': 'USN-8948-1'})
            write('bootstrap-build-provenance.json', {'compiler': 'go1.26.12', 'binary_sha256': 'a' * 64})
            write('trust-build-provenance.json', {'bootstrap_sha256': 'a' * 64})
            write('php-security.json', {'scope': 'synthetic test report'})
            self.assertEqual(parent.validate(root), 'a' * 64)
            write('trust-build-provenance.json', {'bootstrap_sha256': 'b' * 64})
            with self.assertRaises(ValueError):
                parent.validate(root)

    def test_old_missing_or_append_only_node_tuple_rejected(self):
        valid = 'NODE_OPTIONS=--use-openssl-ca\nSSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt\nSSL_CERT_DIR=/etc/ssl/certs\n'
        runtime.require_tuple(valid, False)
        for text in ['', valid.replace('--use-openssl-ca', '--use-bundled-ca'), valid + 'NODE_OPTIONS=--use-openssl-ca\n']:
            with self.assertRaises(ValueError):
                runtime.require_tuple(text, False)
        with self.assertRaises(ValueError):
            runtime.require_tuple(valid, True)

    def test_identical_sdk_metadata_duplicates_preserve_unique_trust_tuple(self):
        for rocky in [False, True]:
            cert = '/etc/pki/tls/certs/ca-bundle.crt' if rocky else '/etc/ssl/certs/ca-certificates.crt'
            directory = '/etc/pki/tls/certs' if rocky else '/etc/ssl/certs'
            controls = [f'NODE_OPTIONS=--use-openssl-ca', f'SSL_CERT_FILE={cert}', f'SSL_CERT_DIR={directory}']
            metadata = ['DOTNET_ROOT=/usr/share/dotnet', 'DOTNET_MULTILEVEL_LOOKUP=0',
                        'DOTNET_NOLOGO=1', 'DOTNET_CLI_TELEMETRY_OPTOUT=1',
                        'CARGO_HOME=/opt/cargo', 'RUSTUP_HOME=/opt/rustup',
                        'GECKOWEBDRIVER=/usr/local/bin/geckodriver']
            valid = '\n'.join(controls + metadata + metadata) + '\n'
            runtime.require_tuple(valid, rocky)
            for line in controls:
                with self.subTest(rocky=rocky, duplicate=line), self.assertRaises(ValueError):
                    runtime.require_tuple(valid + line + '\n', rocky)
            for invalid in ['DOTNET_ROOT=/different', 'BROKEN', '=empty', 'BAD KEY=value']:
                with self.subTest(invalid=invalid), self.assertRaises(ValueError):
                    runtime.require_tuple(valid + invalid + '\n', rocky)

    def test_runner_pins_coherent_and_node24_only(self):
        lock = json.loads((ROOT / 'guest/images/runner-linux-x64.json').read_text())
        self.assertEqual(lock['version'], '2.339.1')
        self.assertEqual(lock['bundled_node24'], '24.24.0')
        self.assertNotIn('bundled_node20', lock)
        self.assertEqual({path for path in lock['files_sha256'] if path.startswith('externals/')},
                         {'externals/node24/bin/node', 'externals/node24_alpine/bin/node'})
        for name in ['scripts/build-image.sh', 'scripts/build-rocky-image.sh']:
            source = (ROOT / name).read_text()
            self.assertIn('runner=' + lock['version'], source)
            self.assertIn('runner_sha=' + lock['sha256'], source)
        ubuntu = json.loads((ROOT / 'guest/images/ubuntu-2604.json').read_text())
        self.assertEqual((ubuntu['runner_version'], ubuntu['runner_sha256']), (lock['version'], lock['sha256']))


if __name__ == '__main__':
    unittest.main()
