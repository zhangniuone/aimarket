#!/usr/bin/env bash
# 生成安卓安装包（arm64，安卓 8 及以上）。用法：bash build-android.sh（Windows 用 Git Bash）
# 需要：build-tools 33.0.2、platform 33 的 android.jar、JDK 17。签名密钥首次运行时生成，请自行备份。
set -e
cd "$(dirname "$0")"
[ -f .tools/env.sh ] && . .tools/env.sh
SDK=${ANDROID_TOOLS:-.tools/android}
BT=$(ls -d $SDK/bt/android-13 2>/dev/null || ls -d $SDK/build-tools/33* | head -1)
JAR=$(ls $SDK/pf/*/android.jar $SDK/platforms/android-33/android.jar 2>/dev/null | head -1)
JAVA=${JAVA17:-/c/Program Files/Eclipse Adoptium/jdk-17.0.17.10-hotspot}
OUT=.tools/android/out
VERSION=$(grep -oE 'Version = "[0-9.]+"' internal/api/server.go | grep -oE '[0-9.]+')
CODE=$(echo "$VERSION" | awk -F. '{print $1*10000+$2*100+$3}')
rm -rf $OUT && mkdir -p $OUT/lib/arm64-v8a $OUT/gen $OUT/classes bin
[ -n "$SKIP_GO" ] || GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o .tools/libaimarket.so ./cmd/aimarket
cp .tools/libaimarket.so $OUT/lib/arm64-v8a/
"$BT/aapt2" compile --dir android/res -o $OUT/res.zip
"$BT/aapt2" link -o $OUT/app.apk -I "$JAR" --manifest android/AndroidManifest.xml --java $OUT/gen --version-name "$VERSION" --version-code "$CODE" $OUT/res.zip
"$JAVA/bin/javac" -encoding UTF-8 --release 8 -Xlint:-options -cp "$JAR" -d $OUT/classes $(find android/java $OUT/gen -name '*.java')
"$JAVA/bin/java" -cp "$BT/lib/d8.jar" com.android.tools.r8.D8 --release --min-api 26 --lib "$JAR" --output $OUT $(find $OUT/classes -name '*.class')
(cd $OUT && "$JAVA/bin/jar" uf app.apk classes.dex lib/arm64-v8a/libaimarket.so)
"$BT/zipalign" -f -p 4 $OUT/app.apk $OUT/aligned.apk
KEY=${ANDROID_KEY:-.tools/android/aimarket.keystore}
if [ ! -f "$KEY" ]; then
  openssl rand -hex 16 > "$KEY.pass"
  "$JAVA/bin/keytool" -genkeypair -keystore "$KEY" -storepass "$(cat "$KEY.pass")" -alias aimarket -keyalg RSA -keysize 3072 -validity 10000 -dname "CN=AI Market" 2>/dev/null
fi
"$JAVA/bin/java" -jar "$BT/lib/apksigner.jar" sign --ks "$KEY" --ks-pass "file:$KEY.pass" --out bin/aimarket-android-arm64.apk $OUT/aligned.apk
rm -f bin/aimarket-android-arm64.apk.idsig
"$JAVA/bin/java" -jar "$BT/lib/apksigner.jar" verify --print-certs bin/aimarket-android-arm64.apk | head -2
"$BT/aapt2" dump badging bin/aimarket-android-arm64.apk | grep -E "^package|sdkVersion|targetSdk|native-code|launchable"
rm -rf $OUT
ls -la bin/aimarket-android-arm64.apk
