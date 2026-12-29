// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "Switchboard",
    platforms: [.macOS(.v14), .iOS(.v17)],
    products: [
        .library(name: "SwitchboardKit", targets: ["SwitchboardKit"]),
        .executable(name: "SwitchboardMac", targets: ["SwitchboardMac"]),
    ],
    targets: [
        .target(name: "SwitchboardKit"),
        .executableTarget(name: "SwitchboardMac", dependencies: ["SwitchboardKit"]),
        .testTarget(
            name: "SwitchboardKitTests",
            dependencies: ["SwitchboardKit"],
            resources: [.copy("Fixtures")]
        ),
    ]
)
