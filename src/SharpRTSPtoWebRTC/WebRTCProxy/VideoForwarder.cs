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

using System;
using System.Diagnostics;

namespace SharpRTSPtoWebRTC.WebRTCProxy
{
    /// <summary>
    /// Decides, frame by frame, which viewers are sent the video's parameter sets before the frame.
    /// </summary>
    /// <remarks>
    /// <para>
    /// A browser is offered no sprop-parameter-sets (WebRTC carries none), so the SPS and PPS of a stream
    ///  only ever reach it in-band. A decoder that has not seen them shows nothing, and one that has a
    ///  key frame without them shows nothing either. So the sets go out before the frame they belong
    ///  with, which <see cref="VideoDelivery"/> does as one call per viewer.
    /// </para>
    /// <para>
    /// They are due at the start of an access unit when: it is a key frame, a second has passed since the
    ///  last time (a viewer joining is caught by this within a second), or the stream has just reconnected.
    ///  On top of that each viewer carries the generation of the sets it was last sent, so a viewer that
    ///  joined - or that was connected when the camera reconnected - is sent the sets with its next frame
    ///  whatever the frame is, and no viewer is left waiting a second for them.
    /// </para>
    /// <para>
    /// An access unit that carries its own SPS or PPS (the camera sends them before a key frame, as most
    ///  do) is left as it is - prepending the held ones would double them, and could put a new SPS with the
    ///  PPS of an older generation. Every viewer that is sent such an access unit holds its sets, so none
    ///  is marked as due once it has gone.
    /// </para>
    /// <para>
    /// The sets are one immutable snapshot (<see cref="VideoParameterSets"/>), replaced whole only when the
    ///  stream's own change - not for a camera that repeats the same SPS and PPS before every key frame. So
    ///  what is prepended is always one generation of them and the newest, and the generation a viewer holds
    ///  moves only when the sets really did.
    /// </para>
    /// </remarks>
    internal sealed class VideoForwarder
    {
        /// <summary>How often the sets are repeated even where no key frame and no join asks for them.</summary>
        public const double ResendSeconds = 1.0;

        private readonly Func<long> _now;
        private readonly long _frequency;
        private readonly object _sync = new object();

        private VideoParameterSets _sets = VideoParameterSets.Empty;
        private int _generation = 1;
        private long _lastSetsAt;
        private bool _setsSent;
        private bool _reconnected;
        private int _previousMarker = 1; // the first packet of a stream starts an access unit

        // the access unit being forwarded: whether it was found to carry its own sets, and whether the sets
        //  were seen due at its start, settled once its last packet (the marker) goes by
        private bool _accessUnitHasSets;

        public VideoForwarder()
            : this(null, 0)
        {
        }

        /// <summary>Of a clock of the test's own: the time between frames is the test's to give.</summary>
        internal VideoForwarder(Func<long> now, long frequency)
        {
            _now = now ?? (() => Stopwatch.GetTimestamp());
            _frequency = frequency > 0 ? frequency : Stopwatch.Frequency;
        }

        /// <summary>The parameter sets as the stream last gave them.</summary>
        public VideoParameterSets Sets
        {
            get { lock (_sync) { return _sets; } }
        }

        /// <summary>The generation of the sets a viewer has to hold to be spared a repeat.</summary>
        public int Generation
        {
            get { lock (_sync) { return _generation; } }
        }

        /// <summary>Notes the stream's latest sets: the SPS, the PPS, the VPS or the DCI, as it came.</summary>
        public void Update(VideoParameterSets sets)
        {
            if (sets == null)
                return;

            lock (_sync)
            {
                // a camera repeats the same SPS and PPS before every key frame: only a change is a generation,
                //  or every key frame would mark every viewer due for the next one
                if (sets.SameAs(_sets))
                    return;

                _sets = sets;
                _generation++;
            }
        }

        /// <summary>
        /// A new RTSP session: every viewer is sent the sets again with its next frame, because the new
        ///  session may open without them and with ones that changed while the camera was away.
        /// </summary>
        public void Restart()
        {
            lock (_sync)
            {
                _reconnected = true;
            }
        }

        /// <summary>
        /// Notes a packet of a stream that has no parameter sets to send (AV1, VP9): the marker only, so an H264
        ///  or H265 stream that follows the same track's state can tell an access unit's start.
        /// </summary>
        public void Skip(bool marker)
        {
            lock (_sync)
            {
                _previousMarker = marker ? 1 : 0;
            }
        }

        /// <summary>
        /// What is to be sent with one packet: whether the sets go before it, and to which viewers.
        /// </summary>
        /// <param name="marker">The packet's RTP marker: set on the last packet of an access unit.</param>
        /// <param name="keyFrameStart">Whether this packet starts a key frame (an IDR, an IRAP).</param>
        /// <param name="isParameterSet">Whether this packet is itself a parameter set of the video.</param>
        public Frame Begin(bool marker, bool keyFrameStart, bool isParameterSet)
        {
            lock (_sync)
            {
                bool starts = _previousMarker != 0;
                if (starts)
                    _accessUnitHasSets = false;

                if (isParameterSet)
                    _accessUnitHasSets = true;

                VideoParameterSets sets = _sets;

                // An access unit that brings its own sets is forwarded as it is: prepending the held ones would
                //  double them, or mix a new SPS with the PPS of another generation. The generation a viewer holds
                //  is settled for it when it is sent the packet.
                bool due = false;
                if (starts && !_accessUnitHasSets && sets.Complete)
                {
                    long now = _now();
                    due = keyFrameStart ||
                        _reconnected ||
                        !_setsSent ||
                        (double)(now - _lastSetsAt) / _frequency >= ResendSeconds;

                    if (due)
                    {
                        _setsSent = true;
                        _reconnected = false;
                        _lastSetsAt = now;
                    }
                }

                if (marker && _accessUnitHasSets)
                    Settle(sets); // the access unit brought its own sets: none need be repeated because of it

                _previousMarker = marker ? 1 : 0;

                return new Frame(due, starts, isParameterSet, _generation, sets);
            }
        }

        // The access unit brought its own sets: the clock of the last time the sets were sent starts now, and a
        //  reconnect is satisfied, because the stream has just told every viewer what it is.
        private void Settle(VideoParameterSets sets)
        {
            _setsSent = sets.Complete;
            _reconnected = false;
            _lastSetsAt = _now();
        }

        /// <summary>
        /// Sends one video packet to a viewer, the sets before it where they are due to this viewer, as one
        /// call so that the two cannot come apart.
        /// </summary>
        /// <returns>False where the viewer's connection threw; it is then left as it was, to be closed by its own
        /// state, and the rest of the viewers are still sent to.</returns>
        public bool SendTo(IViewerSink viewer, in Frame frame, ReadOnlySpan<byte> payload, uint timestamp, bool marker)
        {
            if (viewer == null || !viewer.IsConnected)
                return false;

            bool complete = frame.Sets != null && frame.Sets.Complete;

            // A viewer is prepended the sets when they are due for everyone, or - joining between access units, or
            //  connected when the camera reconnected - when it does not hold this generation yet. It is never put
            //  before the middle of an access unit, which would leave a decoder with a picture cut in two.
            bool prepend = frame.Due ||
                (complete && frame.StartsAccessUnit && !frame.IsParameterSet && viewer.SetsGeneration != frame.Generation);

            try
            {
                VideoDelivery.SendOne(viewer, payload, timestamp, marker, prepend ? frame.Sets : null);
            }
            catch (Exception)
            {
                // a viewer that has gone in the middle of being sent to: not the other viewers' concern. It is not
                //  marked as having the sets, so a reconnect or its next packet tries it again rather than leaving it
                //  a decoder short.
                return false;
            }

            // The viewer holds this generation now when the sets were sent ahead of this packet, or when this packet
            //  is itself one of them. A viewer that joined in the middle of an access unit which carried its own sets
            //  missed those packets, so it stays due and is sent them at the next access unit's start.
            if (complete && (prepend || frame.IsParameterSet))
                viewer.SetsGeneration = frame.Generation;

            return true;
        }

        /// <summary>What one packet carries beyond the payload itself.</summary>
        internal readonly struct Frame
        {
            internal Frame(bool due, bool startsAccessUnit, bool isParameterSet, int generation, VideoParameterSets sets)
            {
                Due = due;
                StartsAccessUnit = startsAccessUnit;
                IsParameterSet = isParameterSet;
                Generation = generation;
                Sets = sets;
            }

            /// <summary>Whether the sets go before this packet for every viewer.</summary>
            public bool Due { get; }

            /// <summary>Whether this packet begins an access unit.</summary>
            public bool StartsAccessUnit { get; }

            /// <summary>Whether this packet is itself a parameter set.</summary>
            public bool IsParameterSet { get; }

            /// <summary>The generation of <see cref="Sets"/>.</summary>
            public int Generation { get; }

            /// <summary>The snapshot of the sets this packet was decided with.</summary>
            public VideoParameterSets Sets { get; }

            /// <summary>What a codec with no parameter sets to send is given: nothing is ever prepended.</summary>
            public static Frame None => new Frame(false, false, false, 0, null);
        }
    }
}
