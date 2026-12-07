plugins {
    id("com.android.application") version "9.1.0" apply false
    id("org.jetbrains.kotlin.android") version "2.2.10" apply false
    id("org.jetbrains.kotlin.plugin.compose") version "2.2.10" apply false
}

// BLITE_ANDROID_BUILD_DIR: build outside the source tree (for file systems
// with a short file-name limit).
System.getenv("BLITE_ANDROID_BUILD_DIR")?.let { dir ->
    allprojects {
        layout.buildDirectory = file("$dir/gradle/${project.name}")
    }
}
