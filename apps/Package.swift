// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "Switchboard",
    platforms: [.macOS(.v14), .iOS(.v17)],
    products: [
        .library(name: "SwitchboardKit", targets: ["SwitchboardKit"]),
        .library(name: "SwitchboardUI", targets: ["SwitchboardUI"]),
        .executable(name: "SwitchboardMac", targets: ["SwitchboardMac"]),
    ],
    targets: [
        .target(name: "SwitchboardKit"),
        .target(name: "SwitchboardUI", dependencies: ["SwitchboardKit"]),
        .executableTarget(name: "SwitchboardMac", dependencies: ["SwitchboardKit", "SwitchboardUI"]),
        .testTarget(
            name: "SwitchboardKitTests",
            dependencies: ["SwitchboardKit", "SwitchboardUI"],
            resources: [.copy("Fixtures")]
        ),
    ]
)
