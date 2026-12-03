"""Effective compute capacity of a cgroups v2 subtree in logical CPUs."""
from pathlib import Path


def capacity(group, hierarchy=Path("/sys/fs/cgroup")):
    group = Path(group).resolve()
    hierarchy = Path(hierarchy).resolve()
    if not group.is_relative_to(hierarchy):
        raise ValueError("compute cgroup outside the cgroups v2 hierarchy")
    cpus = set()
    raw = (group / "cpuset.cpus.effective").read_text().strip()
    for span in raw.split(","):
        first, _, last = span.partition("-")
        cpus.update(range(int(first), int(last or first) + 1))
    if not cpus:
        raise ValueError("empty effective compute CPU set")
    limit = float(len(cpus))
    path = group
    while path != hierarchy:
        quota, period = (path / "cpu.max").read_text().split()
        if quota != "max":
            limit = min(limit, int(quota) / int(period))
        path = path.parent
    if limit <= 0:
        raise ValueError("empty compute CPU capacity")
    return limit
