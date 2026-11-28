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

namespace SharpRTSPtoWebRTC.WebRTCProxy
{
    /// <summary>
    /// What the proxy forwards a stream to: one viewer's tracks.
    /// </summary>
    /// <remarks>
    /// The proxy holds its viewers through this and not through <see cref="WebRtcViewer"/> so that the
    ///  order in which a frame and the parameter sets before it go out can be exercised without a peer
    ///  connection, a camera or a socket - see <see cref="VideoDelivery"/> and its tests.
    /// </remarks>
    internal interface IViewerSink
    {
        /// <summary>Whether the viewer's keys are there, and it is to be sent anything.</summary>
        bool IsConnected { get; }

        /// <summary>A payload of the video, of the viewer's own RTP header and payload type.</summary>
        void SendVideo(ReadOnlySpan<byte> payload, uint timestamp, bool marker);

        /// <summary>A payload of the sound.</summary>
        void SendAudio(ReadOnlySpan<byte> payload, uint timestamp, bool marker);

        /// <summary>
        /// The generation of the video's parameter sets the viewer was last sent: 0 until it has been sent any,
        /// which is what a viewer joining asks for and a camera's reconnect resets.
        /// </summary>
        int SetsGeneration { get; set; }
    }

    /// <summary>
    /// What a single video frame is sent with: the parameter sets before it, where they are due, and then
    /// the frame itself, in that order and to the same viewer.
    /// </summary>
    /// <remarks>
    /// <para>
    /// The two must not come apart. Sent from one place and the frame from another - a reconnect that
    ///  pushes the sets to whoever is connected while the receiving thread forwards a key frame to the
    ///  viewers it took a moment earlier - a viewer may get the sets and miss the frame, or get the frame
    ///  without the sets, and a browser that has a decoder waiting on one of them shows nothing.
    /// </para>
    /// <para>
    /// So the sets are read from one immutable snapshot and written immediately before the frame, per
    ///  viewer, in one call. A viewer that has gone, or whose connection throws, is skipped and the rest
    ///  are sent to; one viewer's leaving never keeps another's frame from going out.
    /// </para>
    /// </remarks>
    internal static class VideoDelivery
    {
        /// <summary>
        /// Sends one video payload to a viewer, the parameter sets before it where
        /// <paramref name="parameterSets"/> is given and complete.
        /// </summary>
        public static void SendOne(IViewerSink viewer, ReadOnlySpan<byte> payload, uint timestamp, bool marker, VideoParameterSets parameterSets)
        {
            if (viewer == null || !viewer.IsConnected)
                return;

            // WebRTC does not support sprop-parameter-sets in the SDP, so they are sent in between the AUs
            //  (VPS of H265 and H266, DCI of H266). A browser needs the SPS and the PPS both to start.
            if (parameterSets != null && parameterSets.Complete)
            {
                if (parameterSets.Dci != null)
                    viewer.SendVideo(parameterSets.Dci, timestamp, false);
                if (parameterSets.Vps != null)
                    viewer.SendVideo(parameterSets.Vps, timestamp, false);
                viewer.SendVideo(parameterSets.Sps, timestamp, false);
                viewer.SendVideo(parameterSets.Pps, timestamp, false);
            }

            viewer.SendVideo(payload, timestamp, marker);
        }

        /// <summary>
        /// Sends one video payload to every connected viewer, of one snapshot of them.
        /// </summary>
        /// <param name="onError">Told of a viewer's own failure, which the others are sent to regardless.</param>
        public static void Send(IViewerSink[] viewers, ReadOnlySpan<byte> payload, uint timestamp, bool marker, VideoParameterSets parameterSets, Action<Exception> onError = null)
        {
            if (viewers == null)
                return;

            foreach (IViewerSink viewer in viewers)
            {
                try
                {
                    SendOne(viewer, payload, timestamp, marker, parameterSets);
                }
                catch (Exception ex)
                {
                    onError?.Invoke(ex);
                }
            }
        }
    }
}
