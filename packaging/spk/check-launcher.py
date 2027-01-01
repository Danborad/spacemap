"""Verify the DSM desktop window, offline assets and standalone SPK service."""
import json
import re
import sys
import tarfile


def check(path):
    with tarfile.open(path) as spk:
        info = {}
        for line in spk.extractfile("INFO").read().decode().splitlines():
            key, value = line.split("=", 1)
            info[key] = value.strip('"')
        with tarfile.open(fileobj=spk.extractfile("package.tgz"), mode="r:gz") as pkg:
            ui = info["dsmuidir"]
            config = json.load(pkg.extractfile(ui + "/config"))
            app = config[".url"][info["dsmappname"]]
            entry = f'/webman/3rdparty/{info["package"]}/index.html'
            if (app.get("type") != "legacy" or app.get("url") != entry
                    or app.get("allUsers") is not False or "port" in app or "protocol" in app):
                raise SystemExit(f"{path}: invalid desktop launcher {app}")
            service = (info["adminprotocol"], info["adminport"], info["adminurl"])
            page = pkg.extractfile(ui + "/index.html").read().decode()
            if service != ("http", "7080", "/") or 'data-dsm-port="7080"' not in page:
                raise SystemExit(f"{path}: inconsistent HTTP service settings")
            for asset in re.findall(r'(?:src|href)="\./([^"?]+)', page):
                if not pkg.getmember(ui + "/" + asset).isfile():
                    raise SystemExit(f"{path}: missing {asset}")
    print(f"{path}: DSM desktop {entry} and HTTP 7080 verified")


if __name__ == "__main__":
    if len(sys.argv) < 2:
        raise SystemExit("Usage: check-launcher.py PACKAGE.spk [...]")
    for filename in sys.argv[1:]:
        check(filename)
