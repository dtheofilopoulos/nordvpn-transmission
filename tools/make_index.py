#!/usr/bin/env python3
"""Writes the Package Center source (site/index.json) for a built .spk.

usage: make_index.py SPK TAG
"""
import hashlib, json, os, re, shutil, sys, tarfile

spk, tag = sys.argv[1], sys.argv[2]
repo = os.environ.get("GITHUB_REPOSITORY", "dtheofilopoulos/nordvpn-transmission")
owner, name = repo.split("/")
pages = f"https://{owner}.github.io/{name}"

with tarfile.open(spk) as t:
    info_txt = t.extractfile("INFO").read().decode()
info = dict(re.findall(r'^(\w+)="(.*)"$', info_txt, re.M))
data = open(spk, "rb").read()

changelog = ""
if os.path.exists("CHANGELOG.md"):
    # First section of CHANGELOG.md, as plain lines
    sec = re.split(r"^## ", open("CHANGELOG.md").read(), flags=re.M)
    if len(sec) > 1:
        lines = [l.strip("- ").strip() for l in sec[1].splitlines()[1:] if l.strip()]
        changelog = "<br>".join(lines)

os.makedirs("site/icons", exist_ok=True)
shutil.copy("spk/PACKAGE_ICON.PNG", "site/icons/icon_64.png")
shutil.copy("spk/PACKAGE_ICON_256.PNG", "site/icons/icon_256.png")
shutil.copy("spk/ui/images/nordvpn_72.png", "site/icons/icon_72.png")

pkg = {
    "package": info["package"],
    "version": info["version"],
    "dname": info["displayname"],
    "desc": info["description"],
    "link": f"https://github.com/{repo}/releases/download/{tag}/{os.path.basename(spk)}",
    "md5": hashlib.md5(data).hexdigest(),
    "sha256": hashlib.sha256(data).hexdigest(),
    "size": len(data),
    "thumbnail": [f"{pages}/icons/icon_72.png", f"{pages}/icons/icon_256.png"],
    "maintainer": info.get("maintainer", ""),
    "maintainer_url": info.get("maintainer_url", ""),
    "distributor": info.get("maintainer", ""),
    "distributor_url": f"https://github.com/{repo}",
    "support_url": info.get("support_url", ""),
    "os_min_ver": info.get("os_min_ver", "7.0-40000"),
    "changelog": changelog,
    "qinst": False,     # show the install wizard (it asks for the access token)
    "qstart": True,
    "qupgrade": True,
    "start": True,
    "thirdparty": True,
    "beta": False,
}
json.dump({"packages": [pkg]}, open("site/index.json", "w"), indent=2)
print(json.dumps(pkg, indent=2))
