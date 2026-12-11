#!/usr/bin/env python3
"""Build deterministic Shokai trial packages. Does not publish anything.

Usage: scripts/build-release.py VERSION OUTPUT_DIR
A dirty tree is refused unless ALLOW_DIRTY=1 (for local readiness builds).
Requires Go (go.mod toolchain), git, and Python 3. Modules must be in the
local cache or downloadable through the configured Go proxy.
"""
import gzip, hashlib, io, json, os, re, shutil, subprocess, sys, tarfile, time, zipfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
PLATFORMS = [("linux","amd64"),("windows","amd64"),("darwin","arm64"),("darwin","amd64")]

def run(*args, **kw):
    return subprocess.run(args, cwd=ROOT, check=True, text=True, capture_output=True, **kw)

def main():
    if len(sys.argv) != 3:
        raise SystemExit(__doc__)
    version, out = sys.argv[1], Path(sys.argv[2]).resolve()
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._+-]*", version):
        raise SystemExit("unsafe VERSION")
    dirty = run("git","status","--porcelain","--untracked-files=normal").stdout
    # Untracked .github/ is local CI material, not part of the build.
    dirty_lines=[x for x in dirty.splitlines() if not x.endswith(" .github/")]
    if dirty_lines and os.environ.get("ALLOW_DIRTY") != "1":
        raise SystemExit("dirty tree; commit first or set ALLOW_DIRTY=1 for a local readiness build")
    if out.exists() and any(out.iterdir()):
        raise SystemExit(f"output directory is not empty: {out}")
    out.mkdir(parents=True, exist_ok=True)
    commit = run("git","rev-parse","HEAD").stdout.strip()
    epoch = int(os.environ.get("SOURCE_DATE_EPOCH") or run("git","show","-s","--format=%ct","HEAD").stdout)
    go_version = run("go","version").stdout.strip()
    stage = out/".stage"; stage.mkdir()
    archives=[]
    for goos, goarch in PLATFORMS:
        platform=f"{goos}-{goarch}"; binary="shokai.exe" if goos=="windows" else "shokai"
        pkgname=f"shokai-{version}-{platform}"; pkg=stage/pkgname; pkg.mkdir()
        env=dict(os.environ, CGO_ENABLED="0", GOOS=goos, GOARCH=goarch, GOFLAGS="-mod=readonly", SOURCE_DATE_EPOCH=str(epoch))
        ldflags=(f"-s -w -buildid= -X shokai/internal/version.Version={version} "
                 f"-X shokai/internal/version.Commit={commit}")
        run("go","build","-trimpath","-buildvcs=false","-ldflags",ldflags,"-o",str(pkg/binary),"./cmd/shokai",env=env)
        (pkg/binary).chmod(0o755)
        deps=binary_deps(pkg/binary)
        start=(ROOT/"docs/trial-package.txt").read_text().replace("@VERSION@",version).replace("@PLATFORM@",platform).replace("@BINARY@",binary)
        (pkg/"START_HERE.txt").write_text(start)
        for src,dst in [("docs/manual.txt","manual.txt"),("docs/install.md","install.md"),("README.md","README.md"),("CHANGELOG.md","CHANGELOG.md"),("LICENSE","LICENSE")]:
            shutil.copyfile(ROOT/src,pkg/dst)
        (pkg/"DEPENDENCIES.txt").write_text("".join(f"{m} {v}\n" for m,v in deps))
        (pkg/"THIRD_PARTY_LICENSES.txt").write_text(licenses(deps))
        if goos=="windows": shutil.copyfile(ROOT/"scripts/Shokaiデモを起動.bat",pkg/"Shokaiデモを起動.bat")
        (pkg/"sbom.spdx.json").write_text(json.dumps(sbom(version,commit,platform,epoch,deps),indent=2,sort_keys=True)+"\n")
        archive=out/(pkgname+(".zip" if goos=="windows" else ".tar.gz"))
        make_archive(pkg,archive,epoch); archives.append(archive)
    shutil.rmtree(stage)
    info=[f"version: {version}",f"commit: {commit}",f"dirty: {'yes' if dirty_lines else 'no'}",f"source_date_epoch: {epoch}",f"go: {go_version}","platforms: "+", ".join(f"{a}-{b}" for a,b in PLATFORMS),"signing: none (Windows unsigned; macOS unsigned and not notarized)",""]
    (out/"BUILDINFO.txt").write_text("\n".join(info))
    sums=[]
    for f in sorted(archives+[out/"BUILDINFO.txt"]):
        sums.append(f"{hashlib.sha256(f.read_bytes()).hexdigest()}  {f.name}")
    (out/"SHA256SUMS.txt").write_text("\n".join(sums)+"\n")
    print("\n".join(sums))

def binary_deps(binary):
    deps=[]
    for line in run("go","version","-m",str(binary)).stdout.splitlines():
        f=line.split()
        if len(f)>=3 and f[0]=="dep": deps.append((f[1],f[2]))
    return sorted(set(deps))

def module_dir(module, version):
    data=json.loads(run("go","list","-m","-json",f"{module}@{version}").stdout)
    if "Dir" not in data:
        run("go","mod","download",f"{module}@{version}")
        data=json.loads(run("go","list","-m","-json",f"{module}@{version}").stdout)
    return Path(data["Dir"])

def licenses(deps):
    parts=["Third-party license and notice files for modules in this binary.\n"]
    goroot=Path(run("go","env","GOROOT").stdout.strip())
    if (goroot/"LICENSE").exists():
        parts += ["\n==== Go standard library / LICENSE ====\n", (goroot/"LICENSE").read_text(errors="replace")]
    for module,version in deps:
        d=module_dir(module,version); found=[]
        for f in sorted(d.iterdir()):
            if f.is_file() and re.match(r"(LICENSE|COPYING|NOTICE|PATENTS)",f.name,re.I): found.append(f)
        if not found: raise SystemExit(f"no license file found for {module} {version}")
        for f in found:
            parts += [f"\n==== {module} {version} / {f.name} ====\n", f.read_text(errors="replace")]
    return "".join(parts)

def sbom(version,commit,platform,epoch,deps):
    created=time.strftime("%Y-%m-%dT%H:%M:%SZ",time.gmtime(epoch))
    packages=[{"SPDXID":"SPDXRef-Package-Shokai","name":"shokai","versionInfo":version,"downloadLocation":"NOASSERTION","filesAnalyzed":False,"supplier":"NOASSERTION","externalRefs":[{"referenceCategory":"OTHER","referenceType":"git-commit","referenceLocator":commit}]}]
    rels=[]
    for i,(m,v) in enumerate(deps,1):
        sid=f"SPDXRef-Package-{i}"
        packages.append({"SPDXID":sid,"name":m,"versionInfo":v,"downloadLocation":"NOASSERTION","filesAnalyzed":False,"licenseConcluded":"NOASSERTION","externalRefs":[{"referenceCategory":"PACKAGE-MANAGER","referenceType":"purl","referenceLocator":f"pkg:golang/{m}@{v}"}]})
        rels.append({"spdxElementId":"SPDXRef-Package-Shokai","relationshipType":"DEPENDS_ON","relatedSpdxElement":sid})
    return {"spdxVersion":"SPDX-2.3","dataLicense":"CC0-1.0","SPDXID":"SPDXRef-DOCUMENT","name":f"shokai-{version}-{platform}","documentNamespace":f"https://example.invalid/shokai/{commit}/{platform}","creationInfo":{"created":created,"creators":["Tool: scripts/build-release.py"]},"packages":packages,"relationships":rels}

def make_archive(pkg,archive,epoch):
    files=sorted(p for p in pkg.rglob("*") if p.is_file())
    if archive.suffix==".zip":
        dt=time.gmtime(max(epoch,315532800))[:6]
        with zipfile.ZipFile(archive,"w",zipfile.ZIP_DEFLATED,compresslevel=9) as z:
            for f in files:
                info=zipfile.ZipInfo(f"{pkg.name}/{f.relative_to(pkg)}",dt)
                info.compress_type=zipfile.ZIP_DEFLATED; info.create_system=3
                info.external_attr=((0o755 if os.access(f,os.X_OK) else 0o644)&0o777)<<16
                z.writestr(info,f.read_bytes(),compress_type=zipfile.ZIP_DEFLATED,compresslevel=9)
    else:
        raw=io.BytesIO()
        with tarfile.open(fileobj=raw,mode="w",format=tarfile.PAX_FORMAT) as t:
            for f in files:
                data=f.read_bytes(); info=tarfile.TarInfo(f"{pkg.name}/{f.relative_to(pkg)}")
                info.size=len(data); info.mtime=epoch; info.uid=info.gid=0; info.uname=info.gname=""
                info.mode=0o755 if os.access(f,os.X_OK) else 0o644
                t.addfile(info,io.BytesIO(data))
        with open(archive,"wb") as fh:
            with gzip.GzipFile(filename="",mode="wb",fileobj=fh,mtime=0,compresslevel=9) as gz: gz.write(raw.getvalue())

if __name__=="__main__": main()
