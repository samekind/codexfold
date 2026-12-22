import Darwin
import Foundation

/// Time the Mac was awake. A wall clock keeps running during sleep, so a
/// ten-second limit measured with one has always passed after a wake.
enum AwakeTime {
    static var uptime: TimeInterval {
        TimeInterval(clock_gettime_nsec_np(CLOCK_UPTIME_RAW)) / 1_000_000_000
    }

    /// Total time asleep since boot. It grows only across a sleep.
    static var asleep: TimeInterval {
        TimeInterval(clock_gettime_nsec_np(CLOCK_MONOTONIC_RAW)) / 1_000_000_000 - uptime
    }
}

struct AwakeDeadline: Comparable {
    private let uptime: TimeInterval

    static func after(_ interval: TimeInterval) -> AwakeDeadline {
        AwakeDeadline(uptime: AwakeTime.uptime + interval)
    }

    var remaining: TimeInterval { uptime - AwakeTime.uptime }
    var hasPassed: Bool { remaining <= 0 }

    static func < (left: AwakeDeadline, right: AwakeDeadline) -> Bool {
        left.uptime < right.uptime
    }
}
