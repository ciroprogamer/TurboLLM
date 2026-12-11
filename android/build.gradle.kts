// litertlm-android 0.20.x ships Java 25 class files built with Kotlin 2.4. The D8/R8 bundled with AGP 8.7.3
// reads neither, so a newer R8 (which also provides D8) is put on the build classpath ahead of AGP's own.
// Drop this once AGP itself bundles an R8 that reads them.
buildscript {
    repositories {
        google()
    }
    dependencies {
        classpath("com.android.tools:r8:9.5.34")
    }
}

plugins {
    alias(libs.plugins.androidApplication) apply false
    alias(libs.plugins.androidLibrary) apply false
    alias(libs.plugins.kotlinAndroid) apply false
    alias(libs.plugins.kotlinMultiplatform) apply false
    alias(libs.plugins.composeMultiplatform) apply false
    alias(libs.plugins.composeCompiler) apply false
    alias(libs.plugins.kotlinxSerialization) apply false
    alias(libs.plugins.gradlePlayPublisher) apply false
}
