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

namespace SharpRTSPtoWebRTC.WebRTCProxy
{
    /// <summary>
    /// The parameter sets a video track carries at one moment: DCI of H266, VPS and SPS and PPS of
    /// H265 and H266, SPS and PPS of H264.
    /// </summary>
    /// <remarks>
    /// <para>
    /// Immutable, and replaced whole when the stream updates one of them. A camera that changes its
    ///  resolution or profile mid-stream sends a new SPS and PPS, and whoever is sent the sets has to be
    ///  sent the new ones, never a mix of the old SPS and the new PPS, or the new SPS and the old - which
    ///  is what four fields read one by one can hand out while they are being written.
    /// </para>
    /// <para>
    /// The arrays are the packet copies and are never written to after the snapshot is made, so handing
    ///  one to a viewer on one thread while another thread replaces the snapshot is safe.
    /// </para>
    /// </remarks>
    internal sealed class VideoParameterSets
    {
        /// <summary>None known yet, and none of a codec that has none to send.</summary>
        public static readonly VideoParameterSets Empty = new VideoParameterSets(null, null, null, null);

        public VideoParameterSets(byte[] dci, byte[] vps, byte[] sps, byte[] pps)
        {
            Dci = dci;
            Vps = vps;
            Sps = sps;
            Pps = pps;
        }

        /// <summary>H266's decoding capability information, or null.</summary>
        public byte[] Dci { get; }

        /// <summary>H265's and H266's video parameter set, or null.</summary>
        public byte[] Vps { get; }

        /// <summary>The sequence parameter set, or null.</summary>
        public byte[] Sps { get; }

        /// <summary>The picture parameter set, or null.</summary>
        public byte[] Pps { get; }

        /// <summary>
        /// Whether a decoder can be started with these: a browser needs both the SPS and the PPS, and
        ///  since WebRTC carries no sprop-parameter-sets, they are only ever sent in-band.
        /// </summary>
        public bool Complete => Sps != null && Pps != null;

        public VideoParameterSets WithDci(byte[] dci) => new VideoParameterSets(dci, Vps, Sps, Pps);

        public VideoParameterSets WithVps(byte[] vps) => new VideoParameterSets(Dci, vps, Sps, Pps);

        public VideoParameterSets WithSps(byte[] sps) => new VideoParameterSets(Dci, Vps, sps, Pps);

        public VideoParameterSets WithPps(byte[] pps) => new VideoParameterSets(Dci, Vps, Sps, pps);

        /// <summary>
        /// Whether these are the same sets as <paramref name="other"/>'s, byte for byte: what a camera repeats before
        /// each key frame is not a new generation, and a viewer that holds them need not be sent them again.
        /// </summary>
        public bool SameAs(VideoParameterSets other)
        {
            if (other == null)
                return false;

            return SameBytes(Dci, other.Dci) && SameBytes(Vps, other.Vps) && SameBytes(Sps, other.Sps) && SameBytes(Pps, other.Pps);
        }

        private static bool SameBytes(byte[] a, byte[] b)
        {
            if (ReferenceEquals(a, b))
                return true;
            if (a == null || b == null || a.Length != b.Length)
                return false;
            for (int i = 0; i < a.Length; i++)
            {
                if (a[i] != b[i])
                    return false;
            }
            return true;
        }
    }
}
