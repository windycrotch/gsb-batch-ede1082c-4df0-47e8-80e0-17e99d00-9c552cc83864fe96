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
    /// The timestamps a track goes out with, carried on across a new RTSP session of the camera.
    /// </summary>
    /// <remarks>
    /// <para>
    /// A new RTSP session starts the camera's RTP timestamps at a fresh random value (RFC 3550), and a
    ///  camera that stalls for a while may come back with one anywhere at all. Passed on as they came, on
    ///  the same SSRC, the browser takes the frames for old ones and drops all of them, and the last
    ///  picture stays.
    /// </para>
    /// <para>
    /// So every value the source gives is mapped onto a timeline of this track's own. While the source
    ///  moves forward by no more than <see cref="MaximumStepSeconds"/>, the value goes through with the
    ///  offset it had, so nothing of the ordinary stream changes. A value that steps back, or forward by
    ///  more than <see cref="MaximumStepSeconds"/> - a new session, or a stream that stalled - starts a
    ///  new offset: the track goes on from the last timestamp sent, by the time that passed, kept between
    ///  one frame (<see cref="MinimumStepSeconds"/>) and <see cref="MaximumStepSeconds"/>. A value equal
    ///  to the last one is another packet of the same frame and does not move it.
    /// </para>
    /// <para>
    /// Reordering is not passed on: a value below the last one is what the browser drops the stream for,
    ///  so it is re-based like a new session. The cameras this forwards rarely send B frames, and a
    ///  timestamp that only ever moves forward is what keeps a browser playing.
    /// </para>
    /// <para>
    /// The timeline is its own lock, because a reconnect is reported from the thread that set the session
    ///  up while the frames are stamped on the thread that receives them.
    /// </para>
    /// </remarks>
    internal sealed class RtpTimeline
    {
        /// <summary>The least a track moves on after a discontinuity, whatever the clock: one frame of 20 ms.</summary>
        public const double MinimumStepSeconds = 0.02;

        /// <summary>The most a track moves on after a discontinuity, however long the gap was.</summary>
        public const double MaximumStepSeconds = 30.0;

        private readonly Func<long> _now;
        private readonly long _frequency;
        private readonly object _sync = new object();

        private bool _started;
        private bool _restart;
        private uint _source;
        private uint _output;
        private uint _offset;
        private long _at;

        public RtpTimeline()
            : this(() => Stopwatch.GetTimestamp(), Stopwatch.Frequency)
        {
        }

        /// <summary>Of a clock of the test's own: elapsed time is the test's to give.</summary>
        internal RtpTimeline(Func<long> now, long frequency)
        {
            if (now == null)
                throw new ArgumentNullException(nameof(now));

            if (frequency <= 0)
                throw new ArgumentOutOfRangeException(nameof(frequency));

            _now = now;
            _frequency = frequency;
        }

        /// <summary>Whether any packet has been stamped yet.</summary>
        public bool Started
        {
            get { lock (_sync) { return _started; } }
        }

        /// <summary>The last timestamp handed out; meaningless until <see cref="Started"/>.</summary>
        public uint Last
        {
            get { lock (_sync) { return _output; } }
        }

        /// <summary>The last timestamp handed out, or false where there has been none.</summary>
        public bool TryLast(out uint timestamp)
        {
            lock (_sync)
            {
                timestamp = _output;
                return _started;
            }
        }

        /// <summary>Notes that the next value comes from a new session and is not to be trusted.</summary>
        public void Restart()
        {
            lock (_sync)
            {
                _restart = true;
            }
        }

        /// <summary>
        /// The timestamp to send a packet that the source stamped <paramref name="source"/>, in ticks of
        /// <paramref name="clockRate"/> a second.
        /// </summary>
        public uint Next(uint source, int clockRate)
        {
            if (clockRate <= 0)
                throw new ArgumentOutOfRangeException(nameof(clockRate));

            lock (_sync)
            {
                long now = _now();
                bool restart = _restart;
                _restart = false;

                if (!_started)
                {
                    _started = true;
                    _source = source;
                    _output = source;
                    _offset = 0;
                    _at = now;
                    return _output;
                }

                if (!restart)
                {
                    // unchecked, so the wrap of the 32 bit clock is the small forward step it is
                    uint delta = unchecked(source - _source);

                    if (delta == 0)
                    {
                        // another packet of the same frame: the timestamp stays, and the time a later
                        //  gap is measured from is this packet's
                        _at = now;
                        return _output;
                    }

                    // forward by no more than the cap: the value as it is
                    if (delta <= MaxStepTicks(clockRate))
                    {
                        _source = source;
                        _output = unchecked(source + _offset);
                        _at = now;
                        return _output;
                    }
                }

                return Discontinuity(source, clockRate, now);
            }
        }

        // A new offset: the track goes on from the last timestamp by the time that passed, kept between
        //  one frame and the cap so that the next frame is a new one and a machine that slept for hours
        //  does not move the stream on by hours.
        private uint Discontinuity(uint source, int clockRate, long now)
        {
            double elapsed = (double)(now - _at) / _frequency;
            if (elapsed < MinimumStepSeconds)
                elapsed = MinimumStepSeconds;
            if (elapsed > MaximumStepSeconds)
                elapsed = MaximumStepSeconds;

            long step = (long)Math.Round(elapsed * clockRate);
            long least = Math.Max(1, (long)Math.Round(MinimumStepSeconds * clockRate));
            if (step < least)
                step = least;

            _offset = unchecked(_output + (uint)step - source);
            _source = source;
            _output = unchecked(source + _offset);
            _at = now;
            return _output;
        }

        private static uint MaxStepTicks(int clockRate) => (uint)(MaximumStepSeconds * clockRate);
    }
}
