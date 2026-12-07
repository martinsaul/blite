# gomobile: the Go side calls these by name over JNI.
-keep class go.** { *; }
-keep class io.saul.blite.core.** { *; }
# The core calls our Listener implementation by its interface methods.
-keep class * implements io.saul.blite.core.blitecore.Listener { *; }
# Crash reports keep line numbers; .release/ keeps mapping.txt for retrace.
-keepattributes SourceFile,LineNumberTable
-renamesourcefileattribute SourceFile
