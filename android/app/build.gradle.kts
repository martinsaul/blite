plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
    id("org.jetbrains.kotlin.plugin.compose")
}

android {
    namespace = "io.saul.bellion"
    compileSdk = 36

    defaultConfig {
        // Final: Play never lets it change.
        applicationId = "io.saul.bellion"
        minSdk = 29
        // Play: new apps and updates target API 36 from 31 August 2026.
        targetSdk = 36
        versionCode = 4
        versionName = "0.1.0"
        // -Pblite.abis=arm64-v8a for a phone-only APK; the Play bundle takes
        // every ABI the AAR has: -Pblite.abis=arm64-v8a,armeabi-v7a,x86_64.
        (project.findProperty("blite.abis") as String?)?.let { ndk { abiFilters += it.split(",") } }
    }

    buildTypes {
        release {
            // Unsigned: the release is signed after the build.
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"), "proguard-rules.pro")
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    kotlinOptions {
        jvmTarget = "17"
    }

    buildFeatures {
        compose = true
        buildConfig = true
    }

    packaging {
        // gomobile's libgojni.so: keep it uncompressed and page-aligned.
        jniLibs { useLegacyPackaging = false }
    }
}

dependencies {
    // The Go core: ./build-core.sh writes it.
    implementation(files("libs/blitecore.aar"))

    val composeBom = platform("androidx.compose:compose-bom:2024.12.01")
    implementation(composeBom)
    implementation("androidx.compose.material3:material3")
    implementation("androidx.compose.material:material-icons-extended")
    implementation("androidx.compose.ui:ui")
    implementation("androidx.core:core-ktx:1.15.0")
    implementation("androidx.lifecycle:lifecycle-runtime-ktx:2.8.7")
    implementation("androidx.activity:activity-compose:1.9.3")
    implementation("androidx.lifecycle:lifecycle-runtime-compose:2.8.7")

    // The QR scanner: CameraX (Camera2 underneath, no Play services) and
    // ZXing's core for decoding (pure Java, ships no R8 rules and needs none).
    val camerax = "1.4.2"
    implementation("androidx.camera:camera-camera2:$camerax")
    implementation("androidx.camera:camera-lifecycle:$camerax")
    implementation("androidx.camera:camera-view:$camerax")
    implementation("com.google.zxing:core:3.5.3")

    testImplementation("junit:junit:4.13.2")
}
