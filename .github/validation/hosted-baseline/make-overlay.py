"""Build a Go overlay for the repository's local performance probes."""
import argparse
import json
from pathlib import Path

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("mode", choices=("go", "capacity"))
parser.add_argument("--repository", type=Path, default=Path.cwd())
args = parser.parse_args()

probes = Path(__file__).resolve().parent
package = args.repository.resolve() / "backend" / "internal" / "connection"
seed = package / "recorded_usage_browser_test.go"
if not seed.is_file():
    parser.error("--repository must point to the Sub-Pool checkout")

if args.mode == "capacity":
    replacements = {seed: probes / "capacity_browser_seed_test.go"}
else:
    names = ("daily_scan_probe_test.go", "warm_cycle_probe_test.go")
    replacements = {package / f"hosted_baseline_{name}": probes / name for name in names}
    if any(path.exists() for path in replacements):
        parser.error("a virtual test name already exists in the package")

if any(not source.is_file() for source in replacements.values()):
    parser.error("a local probe file is missing")
print(json.dumps({"Replace": {str(target): str(source) for target, source in replacements.items()}}, indent=2))
