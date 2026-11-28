// SharpRTSPtoWebRTC
// Copyright (C) 2026 Lukas Volf
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.

using SharpRTSPtoWebRTC.WebRTCProxy;
using System;

namespace SharpRTSPtoWebRTC.Tests
{
    /// <summary>
    /// The timestamps a track goes out with across a camera's reconnect: never back, never a jump beyond the cap.
    /// </summary>
    [TestClass]
    public class RtpTimelineTests
    {
        private const int Clock = 90000;

        // a clock the test gives the time of, in seconds
        private sealed class TestClock
        {
            public long Ticks;
            public long Now() => Ticks;
            public void Advance(double seconds) => Ticks += (long)Math.Round(seconds * Timebase);
            public const long Timebase = 1000; // a thousand ticks a second
        }

        private static RtpTimeline Timeline(TestClock clock) => new RtpTimeline(clock.Now, TestClock.Timebase);

        [TestMethod]
        public void TheFirstPacketStartsWhereTheSourceSays()
        {
            var clock = new TestClock();
            Assert.AreEqual(123456789u, Timeline(clock).Next(123456789, Clock));
        }

        [TestMethod]
        public void AnOrdinaryStreamPassesThroughUntouched()
        {
            var clock = new TestClock();
            var timeline = Timeline(clock);
            uint previous = timeline.Next(1_000_000, Clock);

            for (int i = 1; i < 300; i++)
            {
                clock.Advance(1.0 / 30);
                uint next = timeline.Next(1_000_000 + (uint)(i * 3000), Clock);

                Assert.AreEqual(3000u, next - previous, "a frame of an ordinary stream moved the timestamp");
                previous = next;
            }
        }

        [TestMethod]
        public void EveryPacketOfAFrameHasTheSameTimestamp()
        {
            var clock = new TestClock();
            var timeline = Timeline(clock);
            uint first = timeline.Next(1_000_000, Clock);

            clock.Advance(1.0 / 30);
            Assert.AreEqual(first, timeline.Next(1_000_000, Clock));
            Assert.AreEqual(first, timeline.Next(1_000_000, Clock));
        }

        /// <summary>
        /// The bug this exists for: a fresh random start after a reconnect, passed on as it came, went back in time.
        /// </summary>
        [TestMethod]
        public void AReconnectNeverGoesBack()
        {
            var clock = new TestClock();
            var timeline = Timeline(clock);
            uint before = timeline.Next(2_000_000_000, Clock);
            clock.Advance(1.0 / 30);

            timeline.Restart();
            uint after = timeline.Next(7, Clock); // the new session's random start

            Assert.IsTrue(after > before, $"the timestamp went from {before} back to {after}");
            Assert.IsTrue(after - before >= (uint)(RtpTimeline.MinimumStepSeconds * Clock), "less than the 20 ms floor");
            Assert.IsTrue(after - before <= (uint)(RtpTimeline.MaximumStepSeconds * Clock), "more than the cap");
        }

        [TestMethod]
        public void AReconnectWithoutBeingToldIsStillCaught()
        {
            // the SetupMessageCompleted handler is not the only way a new session shows: a value far back is one too
            var clock = new TestClock();
            var timeline = Timeline(clock);
            uint before = timeline.Next(3_000_000_000, Clock);
            clock.Advance(1.0 / 30);

            uint after = timeline.Next(42, Clock);

            Assert.IsTrue(after > before);
            Assert.IsTrue(after - before >= (uint)(RtpTimeline.MinimumStepSeconds * Clock));
        }

        [TestMethod]
        public void TheStepAfterAReconnectIsTheTimeThatPassedButNeverLessThanAFrame()
        {
            var clock = new TestClock();
            var timeline = Timeline(clock);
            uint before = timeline.Next(1_000_000, Clock);

            timeline.Restart();
            uint after = timeline.Next(9u, Clock); // however soon the packet came

            Assert.AreEqual((uint)(RtpTimeline.MinimumStepSeconds * Clock), after - before);
        }

        [TestMethod]
        public void TheStepAfterAReconnectIsTheTimeThatPassed()
        {
            var clock = new TestClock();
            var timeline = Timeline(clock);
            timeline.Next(1_000_000, Clock);

            clock.Advance(2.0);
            timeline.Restart();
            uint after = timeline.Next(5, Clock);

            Assert.AreEqual((uint)(2.0 * Clock), after - 1_000_000u);
        }

        /// <summary>
        /// A machine that slept for hours, or a stream that stalled for one, must not move the stream on by hours.
        /// </summary>
        [TestMethod]
        public void TheStepIsCappedHoweverLongTheGap()
        {
            var clock = new TestClock();
            var timeline = Timeline(clock);
            uint before = timeline.Next(1_000_000, Clock);

            clock.Advance(5 * 60 * 60); // five hours
            timeline.Restart();
            uint after = timeline.Next(123, Clock);

            Assert.AreEqual((uint)(RtpTimeline.MaximumStepSeconds * Clock), after - before);
        }

        [TestMethod]
        public void ALongStallIsCaughtWithoutBeingTold()
        {
            var clock = new TestClock();
            var timeline = Timeline(clock);
            uint before = timeline.Next(1_000_000, Clock);

            // no Restart: a stream that stalled for minutes, then carried on from where it was
            clock.Advance(120);
            uint after = timeline.Next(1_000_000 + 120 * Clock, Clock);

            Assert.AreEqual((uint)(RtpTimeline.MaximumStepSeconds * Clock), after - before);
        }

        [TestMethod]
        public void TheClockWrapsWithoutAJump()
        {
            var clock = new TestClock();
            var timeline = Timeline(clock);
            uint before = timeline.Next(uint.MaxValue - 1000, Clock);
            clock.Advance(1.0 / 30);

            uint after = timeline.Next(2000, Clock); // 3001 past the wrap

            Assert.AreEqual(3001, unchecked((int)(after - before)));
            Assert.IsTrue(after < before, "it did wrap");
        }

        [TestMethod]
        public void TheOrdinaryOffsetSurvivesAReconnect()
        {
            var clock = new TestClock();
            var timeline = Timeline(clock);
            uint first = timeline.Next(5000, Clock); // the very first value is passed through

            clock.Advance(1.0 / 30);
            timeline.Restart();
            uint carried = timeline.Next(77_000_000, Clock);
            clock.Advance(1.0 / 30);
            uint next = timeline.Next(77_000_000 + 3000, Clock);

            Assert.AreEqual(3000u, next - carried, "the new offset was not kept for the frames after it");
            Assert.IsTrue(carried > first);
        }

        [TestMethod]
        public void ARestartWithNothingSentYetChangesNothing()
        {
            var clock = new TestClock();
            var timeline = Timeline(clock);

            timeline.Restart();

            Assert.AreEqual(987654u, timeline.Next(987654u, Clock), "the first packet still starts where the source says");
        }

        [TestMethod]
        public void ARestartIsUsedOnce()
        {
            var clock = new TestClock();
            var timeline = Timeline(clock);
            timeline.Next(1_000_000, Clock);
            clock.Advance(1.0 / 30);

            timeline.Restart();
            uint carried = timeline.Next(1_000_000 + 3000, Clock);

            // a second restart with no new value: the next ordinary step is forwarded, not carried again
            clock.Advance(1.0 / 30);
            uint next = timeline.Next(1_000_000 + 6000, Clock);

            Assert.AreEqual(3000u, next - carried);
        }

        [TestMethod]
        public void TryLastSaysWhetherAnythingWasSent()
        {
            var clock = new TestClock();
            var timeline = Timeline(clock);

            Assert.IsFalse(timeline.TryLast(out _));
            Assert.IsFalse(timeline.Started);

            uint value = timeline.Next(5555, Clock);

            Assert.IsTrue(timeline.TryLast(out uint last));
            Assert.AreEqual(value, last);
            Assert.AreEqual(value, timeline.Last);
            Assert.IsTrue(timeline.Started);
        }

        [TestMethod]
        public void ATimestampBelowTheLastOneIsRebasedNotPassedOn()
        {
            // what the browser drops the stream for: no value below the last one ever goes out
            var clock = new TestClock();
            var timeline = Timeline(clock);
            uint before = timeline.Next(500, Clock);
            clock.Advance(1.0 / 30);

            uint after = timeline.Next(400, Clock); // a step back within the same session

            Assert.IsTrue(after > before, $"went back from {before} to {after}");
            Assert.IsTrue(after - before >= (uint)(RtpTimeline.MinimumStepSeconds * Clock));
        }

        [TestMethod]
        public void AClockOfNoRateIsRefused()
        {
            var clock = new TestClock();
            Assert.ThrowsExactly<ArgumentOutOfRangeException>(() => Timeline(clock).Next(1, 0));
            Assert.ThrowsExactly<ArgumentOutOfRangeException>(() => Timeline(clock).Next(1, -90000));
        }

        [TestMethod]
        public void TracksCarryOnApart()
        {
            // the video and the sound keep a timeline each: a reconnect of the one does not move the other
            var clock = new TestClock();
            var video = Timeline(clock);
            var audio = Timeline(clock);

            video.Next(1000, Clock);
            clock.Advance(1.0 / 30);
            uint audioBefore = audio.Next(500_000, 48000);

            clock.Advance(1.0 / 30);
            video.Restart();
            audio.Restart();
            video.Next(1, Clock);
            uint audioAfter = audio.Next(960, 48000);

            // the sound carries on from its own last value by the time that passed since its own last packet -
            //  33 ms on this test's clock - not moved at all by the video's restart
            long elapsed = (long)Math.Round(1.0 / 30 * TestClock.Timebase);
            Assert.IsTrue(audioAfter > audioBefore, "the sound's timeline did not carry on");
            Assert.AreEqual((uint)Math.Round((double)elapsed / TestClock.Timebase * 48000), audioAfter - audioBefore,
                "the sound's carried step was not the 33 ms since its own last packet on the 48 kHz clock");
        }
    }
}
