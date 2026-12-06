plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

android {
    namespace = "com.directmesh.app"
    compileSdk = 35

    defaultConfig {
        applicationId = "com.directmesh.app"
        minSdk = 26
        targetSdk = 35
        versionCode = 2
        versionName = "1.2.2"
        val defaultServerUrl = (project.findProperty("DIRECTMESH_SERVER_URL") as String?)
            ?: System.getenv("DIRECTMESH_SERVER_URL")
            ?: "http://your-directmesh-server:60100"
        buildConfigField("String", "DEFAULT_SERVER_URL", "\"$defaultServerUrl\"")
    }

    buildFeatures {
        buildConfig = true
    }

    buildTypes {
        release {
            isMinifyEnabled = false
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
    kotlinOptions {
        jvmTarget = "17"
    }
}

dependencies {
    implementation("androidx.core:core-ktx:1.15.0")
    implementation("androidx.appcompat:appcompat:1.7.0")
    implementation("com.google.android.material:material:1.12.0")
    implementation("androidx.recyclerview:recyclerview:1.3.2")
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-android:1.9.0")
    implementation("com.squareup.okhttp3:okhttp:4.12.0")
    implementation("org.bouncycastle:bcprov-jdk18on:1.78.1")
    implementation("io.getstream:stream-webrtc-android:1.2.2")
}
