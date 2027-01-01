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
            name = info["dsmappname"]
            if (name != "SYNO.SDS.App.SpaceMap.Instance" or info.get("dsmapplaunchname") != name
                    or {"adminport", "adminurl", "adminprotocol"} & info.keys()):
                raise SystemExit(f"{path}: Package Center must launch the DSM application")
            launcher = "SpaceMap-" + info["version"].split("-")[0] + ".js"
            if set(config) != {launcher} or set(config[launcher]) != {name}:
                raise SystemExit(f"{path}: expected a single application module {launcher}")
            app = config[launcher][name]
            if (app.get("type") != "app" or app.get("appWindow") != name
                    or app.get("allUsers") is not False or app.get("allowMultiInstance") is not False
                    or app.get("hidden") is not False or "url" in app or "launchWindow" in app):
                raise SystemExit(f"{path}: invalid desktop launcher {app}")
            entry = f'/webman/3rdparty/{info["package"]}/index.html'
            script = pkg.extractfile(ui + "/" + launcher).read().decode()
            if not all(token in script for token in (name + " = Vue.extend", "v-app-instance",
                                                      "v-app-window", "iframe", entry)):
                raise SystemExit(f"{path}: missing native desktop window or page")
            service = spk.extractfile("scripts/start-stop-status").read().decode()
            page = pkg.extractfile(ui + "/index.html").read().decode()
            if "PORT=7080" not in service or 'data-dsm-port="7080"' not in page:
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
