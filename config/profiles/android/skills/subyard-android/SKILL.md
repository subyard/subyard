---
name: subyard-android
description: Build or test Android apps, find the installed Android SDK or JDK, or request a phone or tablet emulator inside a Subyard yard.
---

Actual toolchain exports live in `/etc/profile.d/subyard-android.sh`; use a login shell
if the profile PATH is missing. L1 defaults: SDK `/srv/cache/android-sdk`, JDK `/opt/jdk-17`,
Gradle cache `/srv/cache/gradle`; L2 Gradle cache: `/home/dev/.gradle`. Exports take precedence.

The shared SDK is read-only; use `android-broker sdk list` and `android-broker sdk install`
for missing packages, rather than a private SDK. Installs are add-only;
Google SDK licenses are accepted automatically and logged. Package grammar/defaults: [Android guide](https://github.com/Subyard/Subyard/blob/master/docs/android.md#additional-sdk-packages).

`timeout 30 android-broker catalog` lists device/API choices;
`timeout 30 android-broker status` checks availability. Failed checks mean readiness is unknown;
skill presence records provisioning, not current pool readiness.

Run tests inside a broker-managed lease:

```sh
android-broker run --device phone --api 35 -- ./gradlew :app:connectedDebugAndroidTest
```

`run` renews/releases the lease and adds `-Dorg.gradle.daemon=false` to `GRADLE_OPTS`
to avoid a daemon retaining a previous lease's ADB port. With `acquire`, always pass `--no-daemon`:
a reused daemon runs connected tests on the emulator of the lease it started in.
Leases of one device and image can share the Android and advertising IDs (`SUBYARD_EMU_START=snapshot`);
add `--fresh` before `--` for first-boot tests or devices that must differ.
Keep `ANDROID_SERIAL`, `ADB_SERVER_SOCKET` (adb CLI) and `ANDROID_ADB_SERVER_PORT`
(AGP/ddmlib loopback port): the serial alone does not identify an allocation.
A green `connected*` build with 0 tests means the tests did not run: check the count in the result XML.
`adb forward`/`adb reverse` ports stay inside the emulator's private network.

To show the operator your screen, `acquire --lease-file ABSOLUTE_PATH`, keep renewing it and run
`android-broker share --control --lease-file ABSOLUTE_PATH`; pass on the printed link verbatim
(drop `--control` for view only) and `unshare` when done. If `share` refuses, pass its reason on to
the operator.
Use the broker for SDK additions and emulator lifecycle; owner yard lifecycle,
credentials and host permissions belong to the operator.
