"""Check both DSM launch routes in the final SPK, including the nested UI."""
import json
import sys
import tarfile


def check(path):
    with tarfile.open(path) as spk:
        info = {}
        for line in spk.extractfile("INFO").read().decode().splitlines():
            key, value = line.split("=", 1)
            info[key] = value.strip('"')
        with tarfile.open(fileobj=spk.extractfile("package.tgz"), mode="r:gz") as pkg:
            config = json.load(pkg.extractfile(info["dsmuidir"] + "/config"))

    app = config[".url"][info["dsmappname"]]
    desktop = (app.get("protocol"), app.get("port"), app.get("url"))
    center = (info["adminprotocol"], info["adminport"], info["adminurl"])
    if app.get("type") != "url" or desktop != center or center != ("http", "7080", "/"):
        raise SystemExit(f"{path}: unexpected DSM launcher {desktop}, Package Center {center}")
    print(f"{path}: DSM desktop and Package Center both target http://<NAS>:7080/")


if __name__ == "__main__":
    if len(sys.argv) < 2:
        raise SystemExit("Usage: check-launcher.py PACKAGE.spk [...]")
    for filename in sys.argv[1:]:
        check(filename)
