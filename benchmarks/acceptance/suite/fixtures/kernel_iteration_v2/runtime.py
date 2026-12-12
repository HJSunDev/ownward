"""Shared external provider for the frozen V2 evaluator."""

from pathlib import Path
import sys

BENCHMARKS = Path(__file__).resolve().parents[4]
if str(BENCHMARKS) not in sys.path:
    sys.path.insert(0, str(BENCHMARKS))
from longmemeval_s.external_intelligence_runtime import (
    CURRENT_DRIVER,
    clean_stale_runtime_roots,
    current_runtime_identity,
    open_external_intelligence_runtime,
    selected_role_profile,
)
