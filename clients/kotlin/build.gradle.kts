plugins {
    kotlin("jvm") version "2.0.21"
    kotlin("plugin.serialization") version "2.0.21"
}

repositories { mavenCentral() }

dependencies {
    implementation("org.jetbrains.kotlinx:kotlinx-serialization-json:1.7.3")
    testImplementation(kotlin("test"))
}

kotlin { jvmToolchain(17) }

tasks.test {
    useJUnitPlatform()
    // The journey test runs a disposable hub built by CI (go build -o ... ./cmd/testhub in hub/).
    environment("SWITCHBOARD_TESTHUB", System.getenv("SWITCHBOARD_TESTHUB") ?: "")
}
