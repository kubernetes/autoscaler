#!/usr/bin/env python3

# Copyright The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# NOTE: This script and the workflow that runs it, .github/workflows/vpa-trivy.yaml,
# were generated with AI. They are not intended for production use.

"""Renders a Markdown vulnerability report from Trivy scans of VPA images.

Usage: trivy-report.py RESULTS_DIR

RESULTS_DIR is searched recursively for metadata.json files. Each one describes
a scanned branch, master or a release branch, and sits next to the Trivy JSON
reports for it:

  metadata.json               {"branch", "release", "build"}
  release/<component>.json    scan of the latest release from the branch
  branch/<component>.json     scan of the latest image built from the branch
  govulncheck.json            optional "govulncheck -format json" output for the
                              source of the latest release

"release" is the version of the latest release, which is empty for master.
"build" is the tag of the latest image built from the branch, which is empty if
there is no recent build. The respective scans are absent if they are empty.

The report lists the vulnerabilities in each release and whether the release
branch fixes them, i.e. whether a new patch release would fix them, as well as
the vulnerabilities on master. The components are released together, so a
vulnerability in one of them is reported as a vulnerability in VPA. With
govulncheck's output, the report also says whether VPA calls the vulnerable
code of each vulnerability in a release. The details
of each branch are in a collapsed section, which starts with a line that is
exactly "<details>" and ends with one that is exactly "</details>". The report
is produced by .github/workflows/vpa-trivy.yaml.
"""

import json
import pathlib
import sys

SEVERITIES = ["CRITICAL", "HIGH", "MEDIUM", "LOW", "UNKNOWN"]


def load_scans(directory):
    """Returns {(id, package): vulnerability} for the Trivy JSON reports of all components in a directory."""
    paths = sorted(directory.glob("*.json"))
    if not paths:
        sys.exit(f"No scans found in {directory}")
    vulns = {}
    for path in paths:
        with open(path, encoding="utf-8") as f:
            report = json.load(f)
        for result in report.get("Results") or []:
            for vuln in result.get("Vulnerabilities") or []:
                vulns[(vuln["VulnerabilityID"], vuln["PkgName"])] = vuln
    return vulns


def load_called(path):
    """Returns {vulnerability ID: whether VPA calls the vulnerable code} for govulncheck's JSON output.

    The output is a stream of JSON objects. Each vulnerability that affects VPA is
    returned under all its IDs, as Trivy may know it by its CVE or GHSA ID.
    """
    with open(path, encoding="utf-8") as f:
        text = f.read()
    decoder, position, aliases, called = json.JSONDecoder(), 0, {}, {}
    while position < len(text):
        if text[position].isspace():
            position += 1
            continue
        message, position = decoder.raw_decode(text, position)
        if "osv" in message:
            aliases[message["osv"]["id"]] = message["osv"].get("aliases") or []
        elif "finding" in message:
            # A finding whose trace names a function is a call of vulnerable code, the
            # other findings only say that its package is imported or its module required.
            finding = message["finding"]
            for name in [finding["osv"], *aliases.get(finding["osv"], [])]:
                called[name] = called.get(name, False) or "function" in finding["trace"][0]
    return called


def severity(vuln):
    value = vuln.get("Severity", "UNKNOWN")
    return value if value in SEVERITIES else "UNKNOWN"


def cell(text):
    return str(text).replace("|", "\\|").replace("\n", " ") or "-"


def code(text):
    return f"`{text}`" if text else ""


def link(vuln):
    url = vuln.get("PrimaryURL")
    return f"[{vuln['VulnerabilityID']}]({url})" if url else vuln["VulnerabilityID"]


def table(headers, vulns, columns):
    """Renders vulnerabilities as a Markdown table.

    columns maps a vulnerability to the cells following the Vulnerability and Severity columns.
    """
    if not vulns:
        return ["None.", ""]
    headers = ["Vulnerability", "Severity", *headers]
    lines = [" | ".join(headers), " | ".join("---" for _ in headers)]
    for vuln in sorted(vulns, key=lambda v: (SEVERITIES.index(severity(v)), v["VulnerabilityID"], v["PkgName"])):
        cells = [link(vuln), severity(vuln), *columns(vuln)]
        lines.append(" | ".join(cell(c) for c in cells))
    return [f"| {line} |" for line in lines] + [""]


def count(vulns):
    """Summarizes vulnerabilities as e.g. "3 (1 HIGH, 2 LOW)"."""
    if not vulns:
        return "0"
    found = [severity(vuln) for vuln in vulns]
    breakdown = ", ".join(f"{found.count(s)} {s}" for s in SEVERITIES if s in found)
    return f"{len(found)} ({breakdown})"


def vulnerabilities(vulns):
    return f"{len(vulns)} vulnerabilit{'y' if len(vulns) == 1 else 'ies'}"


def report_branch(directory):
    """Returns (branch, summary table row, report section lines) for one scanned branch."""
    with open(directory / "metadata.json", encoding="utf-8") as f:
        meta = json.load(f)
    name, tag, build = meta["branch"], meta["release"], meta["build"]
    release = load_scans(directory / "release") if tag else {}
    branch = load_scans(directory / "branch") if build else {}
    fixed = [vuln for key, vuln in release.items() if key not in branch]
    added = [vuln for key, vuln in branch.items() if key not in release]
    called = load_called(directory / "govulncheck.json") if (directory / "govulncheck.json").exists() else None

    def installed(vuln):
        return [vuln["PkgName"], code(vuln.get("InstalledVersion")), code(vuln.get("FixedVersion")),
                vuln.get("Title", "")]

    def in_release(vuln):
        cells = installed(vuln)
        if called is not None:
            cells.insert(0, {True: "✅", False: "❌"}.get(called.get(vuln["VulnerabilityID"]), ""))
        if build:
            cells.insert(0, "❌" if (vuln["VulnerabilityID"], vuln["PkgName"]) in branch else "✅")
        return cells

    headers = ["Package", "Installed", "Fixed version", "Title"]
    release_headers, notes = list(headers), []
    if called is not None:
        release_headers.insert(0, "Called by VPA")
        notes.insert(0, "\"Called by VPA\" is ✅ if VPA's code can reach the vulnerable code, according to"
                        " [govulncheck](https://go.dev/doc/security/vuln/), and \"-\" if govulncheck has no"
                        " verdict, as for vulnerabilities in OS packages.")
    if build:
        release_headers.insert(0, "Fixed in next patch")
        # Both columns use ✅, so the notes name the column when there are two of them.
        notes.insert(0, ("\"Fixed in next patch\" is ✅ if" if called is not None else "A ✅ means that")
                        + f" the latest build of `{name}` no longer has the vulnerability,"
                        " so the next patch release would fix it.")

    version = name.removeprefix("vpa-release-")
    if tag:
        outline = f"{vulnerabilities(release)} in {tag}"
        if called is not None:
            outline += f" ({sum(called.get(vuln['VulnerabilityID'], False) for vuln in release.values())} called by VPA)"
        if build:
            outline += f", {len(fixed)} fixed in the next patch"
        if added:
            outline += f", {len(added)} new on {name}"
    elif build:
        outline = f"{vulnerabilities(branch)} in the latest build"
    else:
        outline = "no recent build"
    lines = [
        "<details>",
        f"<summary><b>VPA {version}</b>: {outline}</summary>",
        "",
        (f"Latest release: `{tag}`. " if tag else "")
        + (f"Latest build of `{name}`: `{build}`." if build else f"There is no recent build of `{name}`."),
        "",
    ]
    if tag:
        lines += [f"### Vulnerabilities in {tag}", ""]
        if notes and release:
            lines += [" ".join(notes), ""]
        lines += table(release_headers, release.values(), in_release)
        if added:
            lines += [
                f"### New on {name}",
                "",
                f"Vulnerabilities on `{name}` that are not in {tag}.",
                "",
                *table(headers, added, installed),
            ]
    elif build:
        lines += [f"### Vulnerabilities on {name}", "", *table(headers, branch.values(), installed)]
    lines += ["</details>", ""]

    summary = [
        version,
        tag or "-",
        count(release.values()) if tag else "-",
        count(fixed) if tag and build else "-",
        count(branch.values()) if build else "-",
    ]
    return name, summary, lines


def newest_first(report):
    """Sorts master before the release branches, and those by descending version."""
    version = report[0].removeprefix("vpa-release-")
    return [] if version == "master" else [-int(part) for part in version.split(".")]


def main():
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    directories = [path.parent for path in pathlib.Path(sys.argv[1]).rglob("metadata.json")]
    if not directories:
        sys.exit(f"No scan results found in {sys.argv[1]}")

    reports = sorted((report_branch(d) for d in directories), key=newest_first)
    headers = ["VPA", "Latest release", "Vulnerabilities in release", "Fixed in next patch",
               "Vulnerabilities in latest build"]
    print("# VPA vulnerability report")
    print()
    print("## Overview")
    print()
    print("| " + " | ".join(headers) + " |")
    print("| " + " | ".join("---" for _ in headers) + " |")
    for _, summary, _ in reports:
        print("| " + " | ".join(summary) + " |")
    print()
    print("## Details")
    print()
    print("Expand a version to see its vulnerabilities.")
    print()
    for _, _, lines in reports:
        print("\n".join(lines))


if __name__ == "__main__":
    main()
