#!/usr/bin/env python3
"""Build deterministic Shokai trial packages. Does not publish anything.

Usage: scripts/build-release.py VERSION OUTPUT_DIR
OUTPUT_DIR must be outside the repository (an in-tree output would dirty
the tree it is meant to describe). A dirty tree is refused unless
ALLOW_DIRTY=1 (for local readiness builds). Requires Go (go.mod
toolchain), git, and Python 3. Modules must be in the local cache or
downloadable through the configured Go proxy.
"""
import gzip, hashlib, io, json, os, re, shutil, subprocess, sys, tarfile, time, zipfile
from pathlib import Path
from urllib.parse import quote

ROOT = Path(__file__).resolve().parent.parent
PLATFORMS = [("linux","amd64"),("windows","amd64"),("darwin","arm64"),("darwin","amd64")]

def run(*args, **kw):
    return subprocess.run(args, cwd=ROOT, check=True, text=True, encoding="utf-8", capture_output=True, **kw)

def main():
    if len(sys.argv) != 3:
        raise SystemExit(__doc__)
    version, out = sys.argv[1], Path(sys.argv[2]).resolve()
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._+-]*", version):
        raise SystemExit("unsafe VERSION")
    if out == ROOT or ROOT in out.parents:
        raise SystemExit(f"output directory must be outside the repository: {out}")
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
        archive_name=pkgname+(".zip" if goos=="windows" else ".tar.gz")
        # Do not inherit the build machine's microarchitecture level:
        # an amd64 package must run on any x86-64, not just this host.
        env=dict(os.environ); env.pop("GOAMD64",None); env.pop("GOARM64",None)
        env.update(CGO_ENABLED="0", GOOS=goos, GOARCH=goarch, GOFLAGS="-mod=readonly", SOURCE_DATE_EPOCH=str(epoch))
        if goarch=="amd64": env["GOAMD64"]="v1"
        ldflags=(f"-s -w -buildid= -X shokai/internal/version.Version={version} "
                 f"-X shokai/internal/version.Commit={commit}")
        run("go","build","-trimpath","-buildvcs=false","-ldflags",ldflags,"-o",str(pkg/binary),"./cmd/shokai",env=env)
        (pkg/binary).chmod(0o755)
        go_runtime, deps=binary_info(pkg/binary)
        start=start_here(version,goos,goarch,platform,binary,archive_name)
        (pkg/"START_HERE.txt").write_text(start,encoding="utf-8",newline="\r\n" if goos=="windows" else "\n")
        for src,dst in [("docs/manual.txt","manual.txt"),("docs/install.md","install.md"),("README.md","README.md"),("CHANGELOG.md","CHANGELOG.md"),("LICENSE","LICENSE")]:
            shutil.copyfile(ROOT/src,pkg/dst)
        (pkg/"DEPENDENCIES.txt").write_text("".join(f"{m} {v}\n" for m,v in deps),encoding="utf-8",newline="\n")
        (pkg/"THIRD_PARTY_LICENSES.txt").write_text(licenses(deps),encoding="utf-8",newline="\n")
        if goos=="windows": shutil.copyfile(ROOT/"scripts/Shokaiデモを起動.bat",pkg/"Shokaiデモを起動.bat")
        binary_sha256=hashlib.sha256((pkg/binary).read_bytes()).hexdigest()
        (pkg/"sbom.spdx.json").write_text(json.dumps(sbom(version,commit,platform,epoch,deps,binary,binary_sha256,go_runtime),indent=2,sort_keys=True)+"\n",encoding="utf-8",newline="\n")
        archive=out/archive_name
        make_archive(pkg,archive,epoch); archives.append(archive)
    shutil.rmtree(stage)
    info=[f"version: {version}",f"commit: {commit}",f"dirty: {'yes' if dirty_lines else 'no'}",f"source_date_epoch: {epoch}",f"go: {go_version}","platforms: "+", ".join(f"{a}-{b}" for a,b in PLATFORMS),"amd64: GOAMD64=v1","signing: none (Windows unsigned; macOS unsigned and not notarized)",""]
    (out/"BUILDINFO.txt").write_text("\n".join(info),encoding="utf-8",newline="\n")
    sums=[]
    for f in sorted(archives+[out/"BUILDINFO.txt"]):
        sums.append(f"{hashlib.sha256(f.read_bytes()).hexdigest()}  {f.name}")
    (out/"SHA256SUMS.txt").write_text("\n".join(sums)+"\n",encoding="utf-8",newline="\n")
    print("\n".join(sums))

def start_here(version,goos,goarch,platform,binary,archive_name):
    """Fill docs/trial-package.txt with this platform's own text.

    One shared template used to ship every platform's commands in
    every package, so a Windows reader met ./shokai.exe and a Linux
    reader met .\\shokai. Only the common prose is shared now; the
    demo, hash command, paths and signing note are per platform, and
    a placeholder left unfilled fails the build instead of shipping.
    """
    demo_password="shokai-demo-1234"  # the known trial-only demo password, manual.txt ch. 3
    if goos=="windows":
        run_cmd=".\\shokai.exe"; sep="\\"
        values={
        "SIGNING_NOTE":
            "- Windows（x86-64）向けです。クロスビルドでコード署名はなく、\n"
            "  SmartScreenやセキュリティソフトが警告を出したり、実行を\n"
            "  止めたりすることがあります。実機検証も主張しません。入手元と\n"
            "  ハッシュを確認でき、所属組織のルールで実行が認められる場合だけ\n"
            "  進めてください。セキュリティ機能を無効化してまで実行せず、\n"
            "  職場PCで禁止されている場合は情報システム部門へ相談してください。",
        "CONTENTS":
            "  START_HERE.txt（このファイル）、Shokaiデモを起動.bat、shokai.exe、\n"
            "  manual.txt、install.md、README.md、CHANGELOG.md、LICENSE、\n"
            "  THIRD_PARTY_LICENSES.txt、DEPENDENCIES.txt、sbom.spdx.json",
        "HASH_SECTION":
            "アーカイブと SHA256SUMS.txt があるフォルダで PowerShell を開き:\n\n"
            f"  Get-FileHash .\\{archive_name} -Algorithm SHA256\n\n"
            "表示される Hash が、SHA256SUMS.txt の同じファイル名の行の値と\n"
            "一致するか確認してください（英字の大文字・小文字の違いは\n"
            "問題ありません）。",
        "DEMO_SECTION":
            "自治体デモ（まずこちら）\n"
            "------------------------\n"
            "ZIPを書き込みできる場所へフォルダとして展開し、\n"
            "「Shokaiデモを起動.bat」をダブルクリックしてください。\n"
            "展開フォルダの data\\shokai.db に自治体デモが作られ、少し待つと\n"
            "ブラウザで http://127.0.0.1:8080 が開きます。起動より先に\n"
            "ブラウザが開いて表示できない場合は、数秒待って再読み込みして\n"
            "ください。自動で開かない場合は、その住所をブラウザに入力します。\n\n"
            "  ログインID（管理者・山田 太郎）: yamada@aozora-city.example.com\n"
            f"  パスワード（デモ共通・試用専用）: {demo_password}\n\n"
            "ほかのデモアカウントは manual.txt 第3章にあります。2回目以降は\n"
            "同じバッチで前回の続きから使えます。ポート8080が既に使われて\n"
            "いる場合は、その旨を表示して起動しません。終了するときは、\n"
            "黒いコンソール画面で Ctrl+C を押すか、その画面を閉じてください\n"
            "（バッチ処理を終了するか尋ねられた場合は Y を入力します）。\n\n"
            "会社デモ（PowerShell、自治体デモとは別のDB）\n"
            "--------------------------------------------\n"
            "自治体デモを止めてから、展開したフォルダで PowerShell を開き:\n\n"
            "  .\\shokai.exe seed -demo company -db shokai-company-demo.db\n"
            "  .\\shokai.exe serve -addr 127.0.0.1:8080 -db shokai-company-demo.db\n\n"
            "ブラウザで http://127.0.0.1:8080 を開きます。\n\n"
            "  ログインID（管理者・青木 遥）: planning@example.com\n"
            f"  パスワード（デモ共通・試用専用）: {demo_password}\n\n"
            "デモは空のDBにだけ入り、既存データがあれば何もしません。\n"
            "自治体デモ・会社デモ・実務では、必ず別のDBファイルを使って\n"
            "ください。\n",
        "PRACTICAL_NOTE":
            "展開フォルダの data\\ は自治体デモ用です。実務データには\n"
            "使わないでください。",
        }
    else:
        run_cmd="./shokai"; sep="/"
        if goos=="darwin":
            machine="macOS（Appleシリコン）" if goarch=="arm64" else "macOS（Intel）"
            signing=(
            f"- {machine}向けです。クロスビルドでコード署名も公証もなく、\n"
            "  Gatekeeperが警告を出したり、実行を止めたりすることがあります。\n"
            "  実機検証も主張しません。入手元とハッシュを確認でき、所属組織の\n"
            "  ルールで実行が認められる場合だけ進めてください。セキュリティ\n"
            "  機能を無効化してまで実行せず、職場のPCで禁止されている場合は\n"
            "  情報システム部門へ相談してください。")
            hash_cmd=f"shasum -a 256 {archive_name}"
        else:
            signing=(
            "- Linux（x86-64）向けです。コード署名はありません。入手元と\n"
            "  ハッシュを確認でき、所属組織のルールで実行が認められる場合だけ\n"
            "  進めてください。")
            hash_cmd=f"sha256sum {archive_name}"
        values={
        "SIGNING_NOTE": signing,
        "CONTENTS":
            "  START_HERE.txt（このファイル）、shokai、manual.txt、install.md、\n"
            "  README.md、CHANGELOG.md、LICENSE、THIRD_PARTY_LICENSES.txt、\n"
            "  DEPENDENCIES.txt、sbom.spdx.json",
        "HASH_SECTION":
            "アーカイブと SHA256SUMS.txt があるフォルダで:\n\n"
            f"  {hash_cmd}\n\n"
            "表示される値が、SHA256SUMS.txt の同じファイル名の行の値と\n"
            "一致するか確認してください。",
        "DEMO_SECTION":
            "デモ\n"
            "----\n"
            "アーカイブを展開し、ターミナルで展開したフォルダへ移動します。\n"
            "自治体デモと会社デモは別のDBファイルで、同時には同じポートで\n"
            "動かしません。どちらもブラウザで http://127.0.0.1:8080 を開き、\n"
            "終了するときはターミナルで Ctrl+C を押します。\n\n"
            "自治体デモ:\n\n"
            "  ./shokai seed -demo government -db shokai-government-demo.db\n"
            "  ./shokai serve -addr 127.0.0.1:8080 -db shokai-government-demo.db\n\n"
            "  ログインID（管理者・山田 太郎）: yamada@aozora-city.example.com\n"
            f"  パスワード（デモ共通・試用専用）: {demo_password}\n\n"
            "会社デモ（自治体デモを止めてから）:\n\n"
            "  ./shokai seed -demo company -db shokai-company-demo.db\n"
            "  ./shokai serve -addr 127.0.0.1:8080 -db shokai-company-demo.db\n\n"
            "  ログインID（管理者・青木 遥）: planning@example.com\n"
            f"  パスワード（デモ共通・試用専用）: {demo_password}\n\n"
            "ほかのデモアカウントは manual.txt 第3章にあります。デモは空の\n"
            "DBにだけ入り、既存データがあれば何もしません。自治体デモ・\n"
            "会社デモ・実務では、必ず別のDBファイルを使ってください。\n",
        "PRACTICAL_NOTE":
            "デモ用DBファイルは実務データには使わないでください。",
        }
    db=f'"<実務データフォルダ>{sep}shokai.db"'
    values.update({
        "VERSION": version, "PLATFORM": platform, "BINARY": binary,
        "ARCHIVE": archive_name, "ATTACHMENTS": "attachments"+sep,
        "CREATE_ADMIN_CMD":
            f"  {run_cmd} create-admin -db {db} -email admin@example.jp -name 管理者 -org-name 最初の部署名 -org-code 部署コード",
        "OPS_COMMANDS":
            f'  {run_cmd} backup -db {db} -to "<別の場所>{sep}shokai-backups"\n'
            f"  {run_cmd} check -db {db}",
        "VERSION_CMD": f"{run_cmd} version",
    })
    text=(ROOT/"docs/trial-package.txt").read_text(encoding="utf-8")
    for key,value in values.items():
        text=text.replace(f"@{key}@",value)
    left=re.findall(r"@[A-Z_]+@",text)
    if left:
        raise SystemExit(f"unfilled START_HERE placeholders for {platform}: {', '.join(sorted(set(left)))}")
    return text

def binary_info(binary):
    """The Go version and modules actually in this binary (`go version -m`),
    not what go.mod asks for: the two can differ, and the SBOM describes
    the file that ships."""
    lines=run("go","version","-m",str(binary)).stdout.splitlines()
    m=re.search(r": (go\S+)\s*$",lines[0]) if lines else None
    if not m:
        raise SystemExit(f"cannot read the Go version from {binary}")
    deps=[]
    for line in lines:
        f=line.split()
        if len(f)>=3 and f[0]=="dep": deps.append((f[1],f[2]))
    return m.group(1), sorted(set(deps))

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
        parts += ["\n==== Go standard library / LICENSE ====\n", (goroot/"LICENSE").read_text(encoding="utf-8",errors="replace")]
    for module,version in deps:
        d=module_dir(module,version); found=[]
        for f in sorted(d.iterdir()):
            if f.is_file() and re.match(r"(LICENSE|COPYING|NOTICE|PATENTS)",f.name,re.I): found.append(f)
        if not found: raise SystemExit(f"no license file found for {module} {version}")
        for f in found:
            parts += [f"\n==== {module} {version} / {f.name} ====\n", f.read_text(encoding="utf-8",errors="replace")]
    return "".join(parts)

def sbom(version,commit,platform,epoch,deps,binary,binary_sha256,go_runtime):
    created=time.strftime("%Y-%m-%dT%H:%M:%SZ",time.gmtime(epoch))
    # NOASSERTION rather than a guessed SPDX expression; the texts
    # themselves ship in the package, which is where a reviewer looks.
    bundled="License and notice texts are bundled in THIRD_PARTY_LICENSES.txt; no SPDX license expression is asserted here."
    packages=[
        {"SPDXID":"SPDXRef-Package-Shokai","name":"shokai","versionInfo":version,"fileName":binary,
         "checksums":[{"algorithm":"SHA256","checksumValue":binary_sha256}],
         "downloadLocation":"NOASSERTION","filesAnalyzed":False,"supplier":"NOASSERTION",
         "licenseConcluded":"NOASSERTION","comments":"The checksum is the binary named in fileName. Shokai's own license text is bundled as LICENSE.",
         "externalRefs":[{"referenceCategory":"OTHER","referenceType":"git-commit","referenceLocator":commit}]},
        {"SPDXID":"SPDXRef-Package-Go","name":"Go standard library and runtime","versionInfo":go_runtime,
         "downloadLocation":"NOASSERTION","filesAnalyzed":False,"licenseConcluded":"NOASSERTION","comments":bundled},
    ]
    rels=[
        {"spdxElementId":"SPDXRef-DOCUMENT","relationshipType":"DESCRIBES","relatedSpdxElement":"SPDXRef-Package-Shokai"},
        {"spdxElementId":"SPDXRef-Package-Shokai","relationshipType":"DEPENDS_ON","relatedSpdxElement":"SPDXRef-Package-Go"},
    ]
    for i,(m,v) in enumerate(deps,1):
        sid=f"SPDXRef-Package-{i}"
        packages.append({"SPDXID":sid,"name":m,"versionInfo":v,"downloadLocation":"NOASSERTION","filesAnalyzed":False,"licenseConcluded":"NOASSERTION","comments":bundled,"externalRefs":[{"referenceCategory":"PACKAGE-MANAGER","referenceType":"purl","referenceLocator":f"pkg:golang/{m}@{v}"}]})
        rels.append({"spdxElementId":"SPDXRef-Package-Shokai","relationshipType":"DEPENDS_ON","relatedSpdxElement":sid})
    return {"spdxVersion":"SPDX-2.3","dataLicense":"CC0-1.0","SPDXID":"SPDXRef-DOCUMENT","name":f"shokai-{version}-{platform}","documentNamespace":f"https://example.invalid/shokai/{quote(version,safe='')}/{commit}/{platform}","creationInfo":{"created":created,"creators":["Tool: scripts/build-release.py"]},"packages":packages,"relationships":rels}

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
