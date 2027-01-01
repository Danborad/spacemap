#!/usr/bin/env bash
set -euo pipefail
umask 022
here=$(cd "$(dirname "$0")" && pwd)
arch=$1 bin=$2 version=$3 icons=$4 out=$5
port=7080
case "$arch" in x86_64|armv8) ;; *) exit 2 ;; esac
[[ "$version" =~ ^([0-9]+)\.([0-9]{1,2})\.([0-9]{1,2})$ ]] || exit 2
build=$((10#${BASH_REMATCH[1]}*10000 + 10#${BASH_REMATCH[2]}*100 + 10#${BASH_REMATCH[3]}))
tmp=$(mktemp -d)
trap 'rm -r "$tmp"' EXIT
pkg=$tmp/pkg
app=$tmp/app
mkdir -p "$pkg"/{scripts,conf} "$app"/{bin,ui/images}
install -m 755 "$bin" "$app/bin/spacemap"
install -m 644 "$icons"/app_*.png "$app/ui/images/"
install -m 644 "$icons/ICON.PNG" "$pkg/PACKAGE_ICON.PNG"
install -m 644 "$icons/ICON_256.PNG" "$pkg/PACKAGE_ICON_256.PNG"
install -m 755 "$here/start-stop-status" "$pkg/scripts/"
for hook in preinst postinst preuninst postuninst preupgrade postupgrade; do
    printf '#!/bin/sh\nexit 0\n' > "$pkg/scripts/$hook"
    chmod 755 "$pkg/scripts/$hook"
done
echo '{"defaults":{"run-as":"package"}}' > "$pkg/conf/privilege"
echo '{}' > "$pkg/conf/resource"
# DSM only permits same-origin frames by default. Serve the UI from the package
# web directory; only API requests go to the standalone HTTP service.
web="$here/../../web"
mkdir -p "$app/ui"/{assets,css,js}
install -m 644 "$web/favicon.svg" "$app/ui/"
install -m 644 "$web/assets/echarts.min.js" "$app/ui/assets/"
install -m 644 "$web/css/style.css" "$app/ui/css/"
install -m 644 "$web/js"/{theme,paths,utils,api,charts,app}.js "$app/ui/js/"
sed -e "s/<html lang=\"zh-CN\">/<html lang=\"zh-CN\" data-dsm-port=\"$port\">/" \
    -e '/ugos-bridge.js/d' "$web/index.html" > "$app/ui/index.html"
# DSM dispatches both .url and legacy entries to a separate browser window.
# Register the application class under the filename DSM must load instead.
launcher="SpaceMap-${version}.js"
install -m 644 "$here/SpaceMap.js" "$app/ui/$launcher"
app_class="SYNO.SDS.App.SpaceMap.Instance"
cat > "$app/ui/config" <<JSON
{
    "$launcher": {
        "$app_class": {
            "type": "app",
            "appWindow": "$app_class",
            "title": "SpaceMap",
            "icon": "images/app_{0}.png",
            "allowMultiInstance": false,
            "allUsers": false,
            "hidden": false
        }
    }
}
JSON
tar --format=ustar --owner=0 --group=0 -czf "$pkg/package.tgz" -C "$app" bin ui
cat > "$pkg/INFO" <<INFO
package="SpaceMap"
displayname="SpaceMap"
version="$version-$build"
arch="$arch"
os_min_ver="7.0-41890"
maintainer="Danborad"
maintainer_url="https://github.com/Danborad/spacemap"
description="Analyze disk usage and find duplicate files. Grant shared folder permissions to the SpaceMap system internal user."
description_chs="分析存储空间、查找重复文件。请为系统内部用户 SpaceMap 授予共享文件夹权限，并在应用设置中启用访问密码。"
startable="yes"
dsmuidir="ui"
dsmappname="$app_class"
dsmapplaunchname="$app_class"
checksum="$(md5sum "$pkg/package.tgz" | cut -d ' ' -f1)"
INFO
tar --format=ustar --owner=0 --group=0 -cf "$out/SpaceMap_${version}_${arch}.spk" -C "$pkg" \
    INFO PACKAGE_ICON.PNG PACKAGE_ICON_256.PNG conf scripts package.tgz
