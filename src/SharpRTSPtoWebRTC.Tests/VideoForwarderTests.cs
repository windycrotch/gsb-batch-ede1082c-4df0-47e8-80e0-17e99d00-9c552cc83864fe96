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
using System.Collections.Generic;
using System.Linq;
using System.Threading;
using System.Threading.Tasks;

namespace SharpRTSPtoWebRTC.Tests
{
    /// <summary>
    /// Which viewers are sent the video's parameter sets before which frame: a reconnect, a viewer joining,
    /// a stream that updates them, and a viewer leaving while it is being sent to.
    /// </summary>
    [TestClass]
    public class VideoForwarderTests
    {
        private static readonly byte[] Sps1 = { 0x67, 0x4D, 0x00, 0x28 };
        private static readonly byte[] Pps1 = { 0x68, 0xCE };
        private static readonly byte[] Sps2 = { 0x67, 0x64, 0x00, 0x1E };
        private static readonly byte[] Pps2 = { 0x68, 0xEE };
        private static readonly byte[] Idr = { 0x65, 0x88 };
        private static readonly byte[] Frame = { 0x41, 0x9A };

        private static VideoParameterSets Sets(byte[] sps, byte[] pps) => new VideoParameterSets(null, null, sps, pps);

        private sealed class TestClock
        {
            public long Ticks;
            public const long Timebase = 1000;
            public long Now() => Ticks;
            public void Advance(double seconds) => Ticks += (long)Math.Round(seconds * Timebase);
        }

        // what one viewer was sent, in the order it was sent
        private sealed class FakeViewer : IViewerSink
        {
            public readonly List<byte[]> Sent = new List<byte[]>();
            public readonly List<uint> Timestamps = new List<uint>();
            public bool IsConnected { get; set; } = true;
            public int SetsGeneration { get; set; }
            public bool ThrowOnSend { get; set; }

            public void SendVideo(ReadOnlySpan<byte> payload, uint timestamp, bool marker)
            {
                if (ThrowOnSend)
                    throw new InvalidOperationException("the viewer's connection went away");
                lock (Sent)
                {
                    Sent.Add(payload.ToArray());
                    Timestamps.Add(timestamp);
                }
            }

            public void SendAudio(ReadOnlySpan<byte> payload, uint timestamp, bool marker) { }

            public byte[][] Video => Sent.ToArray();

            // whether the last payload sent was preceded by an SPS and a PPS
            public bool LastHasSetsBeforeIt()
            {
                byte[][] sent = Video;
                int n = sent.Length;
                return n >= 3
                    && (sent[n - 3][0] & 0x1F) == 7
                    && (sent[n - 2][0] & 0x1F) == 8;
            }
        }

        // one packet of a stream, as the proxy hands it to the forwarder
        private static void Packet(VideoForwarder forwarder, IViewerSink[] viewers, byte[] payload, bool marker, bool keyFrame, bool parameterSet, uint timestamp)
        {
            var frame = forwarder.Begin(marker, keyFrame, parameterSet);
            foreach (IViewerSink viewer in viewers)
                forwarder.SendTo(viewer, frame, payload, timestamp, marker);
        }

        [TestMethod]
        public void AKeyFrameIsFollowedByTheSetsForEveryViewer()
        {
            var clock = new TestClock();
            var forwarder = new VideoForwarder(clock.Now, TestClock.Timebase);
            forwarder.Update(Sets(Sps1, Pps1));
            var a = new FakeViewer();
            var b = new FakeViewer();

            Packet(forwarder, new IViewerSink[] { a, b }, Idr, true, true, false, 1000);

            Assert.IsTrue(a.LastHasSetsBeforeIt(), "the first viewer got the key frame without its sets");
            Assert.IsTrue(b.LastHasSetsBeforeIt(), "the second viewer got the key frame without its sets");
        }

        [TestMethod]
        public void TheSetsAreNotRepeatedOnEveryFrame()
        {
            var clock = new TestClock();
            var forwarder = new VideoForwarder(clock.Now, TestClock.Timebase);
            forwarder.Update(Sets(Sps1, Pps1));
            var viewer = new FakeViewer();

            Packet(forwarder, new[] { viewer }, Idr, true, true, false, 1000);
            clock.Advance(0.1);
            Packet(forwarder, new[] { viewer }, Frame, true, false, false, 4000);

            Assert.AreEqual(4, viewer.Sent.Count, "the sets went out with the ordinary frame as well");
        }

        [TestMethod]
        public void TheSetsAreRepeatedWhenASecondHasPassed()
        {
            var clock = new TestClock();
            var forwarder = new VideoForwarder(clock.Now, TestClock.Timebase);
            forwarder.Update(Sets(Sps1, Pps1));
            var viewer = new FakeViewer();

            Packet(forwarder, new[] { viewer }, Frame, true, false, false, 1000);
            clock.Advance(VideoForwarder.ResendSeconds + 0.01);
            Packet(forwarder, new[] { viewer }, Frame, true, false, false, 4000);

            Assert.AreEqual(6, viewer.Sent.Count, "the sets were not repeated after a second");
        }

        [TestMethod]
        public void AViewerJoiningIsSentTheSetsWithItsNextFrame()
        {
            var clock = new TestClock();
            var forwarder = new VideoForwarder(clock.Now, TestClock.Timebase);
            forwarder.Update(Sets(Sps1, Pps1));
            var old = new FakeViewer();
            Packet(forwarder, new[] { old }, Idr, true, true, false, 1000);

            // the sets have just gone out, so they are not yet due by the clock; the joining viewer asks for them
            var joining = new FakeViewer();
            clock.Advance(0.05);
            Packet(forwarder, new IViewerSink[] { old, joining }, Frame, true, false, false, 4000);

            Assert.IsTrue(joining.LastHasSetsBeforeIt(), "the viewer that joined was not sent the sets");
            Assert.AreEqual(4, old.Sent.Count, "the viewer that already had the sets was sent them again for nothing");
        }

        [TestMethod]
        public void AViewerJoiningInTheMiddleOfAnAccessUnitIsSentTheSetsBeforeItsNextOne()
        {
            // a multi-packet key frame: the sets go with its first packet, and the viewer arrives at its second
            var clock = new TestClock();
            var forwarder = new VideoForwarder(clock.Now, TestClock.Timebase);
            forwarder.Update(Sets(Sps1, Pps1));
            var old = new FakeViewer();

            var first = forwarder.Begin(false, true, false);
            forwarder.SendTo(old, first, Idr, 1000, false);
            clock.Advance(0.01);
            var joining = new FakeViewer();
            var second = forwarder.Begin(true, false, false);
            forwarder.SendTo(old, second, Frame, 1000, true);
            forwarder.SendTo(joining, second, Frame, 1000, true); // joined after the sets went by

            Assert.AreEqual(1, joining.Sent.Count, "the sets were put in the middle of the access unit, or sent twice");

            // the next access unit, though an ordinary frame, carries the sets for the viewer that joined late
            clock.Advance(0.01);
            Packet(forwarder, new IViewerSink[] { old, joining }, Frame, true, false, false, 7000);

            Assert.IsTrue(joining.LastHasSetsBeforeIt(), "the late joiner was left without the sets until the next key frame");
        }

        [TestMethod]
        public void AReconnectSendsTheSetsToEveryViewerWithTheNextFrame()
        {
            var clock = new TestClock();
            var forwarder = new VideoForwarder(clock.Now, TestClock.Timebase);
            forwarder.Update(Sets(Sps1, Pps1));
            var a = new FakeViewer();
            var b = new FakeViewer();

            Packet(forwarder, new IViewerSink[] { a, b }, Idr, true, true, false, 1000);
            a.Sent.Clear();
            b.Sent.Clear();

            clock.Advance(0.05);
            forwarder.Restart();

            // the new session opens with an ordinary frame, not a key frame
            Packet(forwarder, new IViewerSink[] { a, b }, Frame, true, false, false, 4000);

            Assert.AreEqual(3, a.Sent.Count, "the first viewer was not sent the sets after the reconnect");
            Assert.AreEqual(3, b.Sent.Count, "the second viewer was not sent the sets after the reconnect");
        }

        [TestMethod]
        public void AfterTheReconnectOnlyTheNextFrameCarriesThem()
        {
            var clock = new TestClock();
            var forwarder = new VideoForwarder(clock.Now, TestClock.Timebase);
            forwarder.Update(Sets(Sps1, Pps1));
            var viewer = new FakeViewer();

            Packet(forwarder, new[] { viewer }, Frame, true, false, false, 1000);
            viewer.Sent.Clear();

            forwarder.Restart();
            clock.Advance(0.01);
            Packet(forwarder, new[] { viewer }, Frame, true, false, false, 2000);
            clock.Advance(0.01);
            Packet(forwarder, new[] { viewer }, Frame, true, false, false, 3000);

            Assert.AreEqual(4, viewer.Sent.Count, "the sets went out again on the frame after the first");
        }

        [TestMethod]
        public void SetsTheStreamUpdatesAreTheOnesSentAfterwards()
        {
            var clock = new TestClock();
            var forwarder = new VideoForwarder(clock.Now, TestClock.Timebase);
            forwarder.Update(Sets(Sps1, Pps1));
            var viewer = new FakeViewer();

            Packet(forwarder, new[] { viewer }, Idr, true, true, false, 1000);
            viewer.Sent.Clear();

            // the camera sends new sets, then a key frame
            forwarder.Update(Sets(Sps2, Pps2));
            clock.Advance(0.05);
            Packet(forwarder, new[] { viewer }, Idr, true, true, false, 4000);

            Assert.AreEqual(3, viewer.Sent.Count);
            CollectionAssert.AreEqual(Sps2, viewer.Sent[0], "the old SPS was sent, not the new one");
            CollectionAssert.AreEqual(Pps2, viewer.Sent[1], "the old PPS was sent, not the new one");
        }

        [TestMethod]
        public void AnAccessUnitThatBringsItsOwnSetsIsNotGivenTheHeldOnes()
        {
            // the stream sends SPS and PPS itself: they must go as they came, not be doubled by the held ones
            var clock = new TestClock();
            var forwarder = new VideoForwarder(clock.Now, TestClock.Timebase);
            forwarder.Update(Sets(Sps2, Pps2)); // an old generation, held
            var viewer = new FakeViewer();

            Packet(forwarder, new[] { viewer }, Sps1, false, false, true, 1000);
            Packet(forwarder, new[] { viewer }, Pps1, false, false, true, 1000);
            Packet(forwarder, new[] { viewer }, Idr, true, true, false, 1000);

            CollectionAssert.AreEqual(
                new[] { 0x07, 0x08, 0x05 },
                viewer.Sent.Select(p => p[0] & 0x1F).ToArray(),
                "the access unit's own sets were not what went out, or the held ones went out as well");
        }

        [TestMethod]
        public void AViewerThatLeavesMidSendDoesNotStopTheOthers()
        {
            var clock = new TestClock();
            var forwarder = new VideoForwarder(clock.Now, TestClock.Timebase);
            forwarder.Update(Sets(Sps1, Pps1));
            var leaving = new FakeViewer { ThrowOnSend = true };
            var staying = new FakeViewer();

            var frame = forwarder.Begin(true, true, false);
            bool leftSent = forwarder.SendTo(leaving, frame, Idr, 1000, true);
            bool staySent = forwarder.SendTo(staying, frame, Idr, 1000, true);

            Assert.IsFalse(leftSent, "the leaving viewer was reported as sent to");
            Assert.IsTrue(staySent, "the viewer that stayed was not sent to");
            Assert.IsTrue(staying.LastHasSetsBeforeIt(), "the viewer that stayed was not sent the frame with its sets");
        }

        [TestMethod]
        public void OneCallPerViewerCarriesTheSetsAndTheFrameTogether()
        {
            // no interleaving can put one viewer's sets with another's frame: each viewer's is its own call
            var clock = new TestClock();
            var forwarder = new VideoForwarder(clock.Now, TestClock.Timebase);
            forwarder.Update(Sets(Sps1, Pps1));
            var a = new FakeViewer();
            var b = new FakeViewer();

            Packet(forwarder, new IViewerSink[] { a, b }, Idr, true, true, false, 1000);

            CollectionAssert.AreEqual(a.Sent, b.Sent, "the two viewers were sent different things");
        }

        /// <summary>
        /// A reconnect and a viewer joining at the same time: the model is the concurrency check - a viewer either
        /// has the sets before the frame or is sent them with it, and never the frame without them.
        /// </summary>
        [TestMethod]
        public void AReconnectAndAJoinAtOnceLeaveNoViewerWithoutTheSets()
        {
            for (int run = 0; run < 200; run++)
            {
                var clock = new TestClock();
                var forwarder = new VideoForwarder(clock.Now, TestClock.Timebase);
                forwarder.Update(Sets(Sps1, Pps1));
                var first = new FakeViewer();
                Packet(forwarder, new[] { first }, Idr, true, true, false, 1000);
                clock.Advance(0.05);

                var joining = new FakeViewer();
                using var start = new ManualResetEventSlim();

                Task reconnecting = Task.Run(() => { start.Wait(); forwarder.Restart(); });
                Task packet = Task.Run(() =>
                {
                    start.Wait();
                    Packet(forwarder, new IViewerSink[] { first, joining }, Frame, true, false, false, 4000);
                });
                start.Set();
                Task.WaitAll(reconnecting, packet);

                // whichever order they went in, the joining viewer is sent the sets with the next frame; here the
                //  frame was the next one, so it carries them
                Assert.IsTrue(joining.Sent.Count == 0 || joining.LastHasSetsBeforeIt(),
                    $"run {run}: the joining viewer got the frame without the sets");
            }
        }

        [TestMethod]
        public void AStreamOfManyFramesNeverHasAKeyFrameWithoutSets()
        {
            var clock = new TestClock();
            var forwarder = new VideoForwarder(clock.Now, TestClock.Timebase);
            forwarder.Update(Sets(Sps1, Pps1));
            var viewer = new FakeViewer();

            uint ts = 0;
            for (int i = 0; i < 500; i++)
            {
                bool key = i % 30 == 0;
                Packet(forwarder, new[] { viewer }, key ? Idr : Frame, true, key, false, ts += 3000);
                clock.Advance(1.0 / 30);
            }

            // every key frame is preceded by the sets; check each occurrence in the sent list
            byte[][] sent = viewer.Video;
            for (int i = 0; i < sent.Length; i++)
            {
                if ((sent[i][0] & 0x1F) == 5)
                {
                    Assert.IsTrue(i >= 2 && (sent[i - 2][0] & 0x1F) == 7 && (sent[i - 1][0] & 0x1F) == 8,
                        $"the key frame at {i} had no SPS and PPS just before it");
                }
            }
        }

        [TestMethod]
        public void TheSetsAreHeldWholeAndNeverMixed()
        {
            var sets = Sets(Sps1, Pps1);
            var updated = sets.WithSps(Sps2);

            CollectionAssert.AreEqual(Sps2, updated.Sps);
            CollectionAssert.AreEqual(Pps1, updated.Pps, "the PPS was not the one from before");
            CollectionAssert.AreEqual(Sps1, sets.Sps, "the old snapshot changed");
        }

        [TestMethod]
        public void AnIncompleteSnapshotIsNeverSent()
        {
            var clock = new TestClock();
            var forwarder = new VideoForwarder(clock.Now, TestClock.Timebase);
            forwarder.Update(new VideoParameterSets(null, null, Sps1, null)); // an SPS without a PPS
            var viewer = new FakeViewer();

            Packet(forwarder, new[] { viewer }, Idr, true, true, false, 1000);

            Assert.AreEqual(1, viewer.Sent.Count, "an SPS with no PPS went out, and a decoder cannot use it");
        }

        [TestMethod]
        public void ANullSnapshotIsIgnored()
        {
            var forwarder = new VideoForwarder();
            forwarder.Update(Sets(Sps1, Pps1));
            forwarder.Update(null);

            CollectionAssert.AreEqual(Sps1, forwarder.Sets.Sps);
        }
    }
}
