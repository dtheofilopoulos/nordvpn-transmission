#!/bin/sh
# Builds out/NordVPN_Transmission_<version>-<build>.spk
#   ./build.sh [build-number]
set -e
cd "$(dirname "$0")"
VER=$(cat VERSION)
BUILD=$(printf '%04d' "${1:-1}")
rm -rf out stage && mkdir -p out stage/pkg/bin stage/spk
(cd src && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags "-s -w -X main.version=$VER-$BUILD" -o ../stage/pkg/bin/nordvpnd .)
cp scripts/root-helper.sh stage/pkg/bin/
cp -r spk/ui stage/pkg/ui
cp src/panel.html stage/pkg/ui/index.html
cp src/icon.png stage/pkg/ui/icon.png
cp src/manrope.woff2 stage/pkg/ui/manrope.woff2
cp src/manrope-greek.woff2 stage/pkg/ui/manrope-greek.woff2
sed -i "s/@VERSION@/$VER-$BUILD/" stage/pkg/ui/config
chmod 755 stage/pkg/ui/index.cgi
cp LICENSE THIRD_PARTY_NOTICES stage/pkg/
tar -C stage/pkg --owner=0 --group=0 -czf stage/spk/package.tgz .
cp -r spk/scripts spk/conf spk/WIZARD_UIFILES spk/PACKAGE_ICON.PNG spk/PACKAGE_ICON_256.PNG LICENSE stage/spk/
SUM=$(md5sum stage/spk/package.tgz | cut -d' ' -f1)
sed -e "s/@VERSION@/$VER-$BUILD/" -e "s/@CHECKSUM@/$SUM/" spk/INFO.in > stage/spk/INFO
SPK="out/NordVPN_Transmission_$VER-$BUILD.spk"
tar -C stage/spk --owner=0 --group=0 --format=gnu -cf "$SPK" \
    INFO package.tgz scripts conf WIZARD_UIFILES PACKAGE_ICON.PNG PACKAGE_ICON_256.PNG LICENSE
echo "$SPK"
