using System.Runtime.InteropServices;
using Avalonia;
using Avalonia.Controls;
using Avalonia.Media;
using Avalonia.Media.Imaging;
using Avalonia.Platform;
using Avalonia.Threading;
using LibVLCSharp.Shared;

namespace HydraDesktop.UI.Controls;

public sealed class LibVlcBitmapPlayer : IDisposable
{
    private const uint FrameWidth = 640;
    private const uint FrameHeight = 360;
    private const uint Pitch = FrameWidth * 4;

    private readonly MediaPlayer _mp;
    private readonly Image _targetImage;
    private readonly WriteableBitmap _bitmap;
    private readonly byte[] _frameBuffer;
    private readonly GCHandle _pinnedHandle;
    private readonly IntPtr _bufferPtr;
    private int _renderPending;
    private bool _disposed;

    public LibVlcBitmapPlayer(LibVLC libVlc, string url, Image targetImage, Action<string> onStatus)
    {
        _targetImage = targetImage;
        _bitmap = new WriteableBitmap(
            new PixelSize((int)FrameWidth, (int)FrameHeight),
            new Vector(96, 96),
            PixelFormat.Bgra8888,
            AlphaFormat.Opaque);
        _targetImage.Source = _bitmap;
        _targetImage.Stretch = Stretch.Uniform;

        _frameBuffer = new byte[Pitch * FrameHeight];
        _pinnedHandle = GCHandle.Alloc(_frameBuffer, GCHandleType.Pinned);
        _bufferPtr = _pinnedHandle.AddrOfPinnedObject();

        _mp = new MediaPlayer(libVlc);
        _mp.SetVideoFormat("RV32", FrameWidth, FrameHeight, Pitch);
        _mp.SetVideoCallbacks(LockCallback, UnlockCallback, DisplayCallback);

        _mp.Playing += (_, _) => Dispatcher.UIThread.Post(() => onStatus("ONLINE"));
        _mp.EncounteredError += (_, _) => Dispatcher.UIThread.Post(() => onStatus("OFFLINE"));
        _mp.EndReached += (_, _) => Dispatcher.UIThread.Post(() => onStatus("ENCERRADO"));

        using var media = new Media(libVlc, url, FromType.FromLocation);
        media.AddOption(":rtsp-tcp");
        media.AddOption(":network-caching=150");
        _mp.Play(media);
    }

    private IntPtr LockCallback(IntPtr opaque, IntPtr planes)
    {
        Marshal.WriteIntPtr(planes, _bufferPtr);
        return IntPtr.Zero;
    }

    private void UnlockCallback(IntPtr opaque, IntPtr picture, IntPtr planes) { }

    private void DisplayCallback(IntPtr opaque, IntPtr picture)
    {
        if (_disposed) return;
        if (Interlocked.Exchange(ref _renderPending, 1) != 0) return;

        Dispatcher.UIThread.Post(() =>
        {
            try
            {
                if (_disposed) return;
                using var fb = _bitmap.Lock();
                Marshal.Copy(_frameBuffer, 0, fb.Address, _frameBuffer.Length);
                _targetImage.InvalidateVisual();
            }
            finally
            {
                Interlocked.Exchange(ref _renderPending, 0);
            }
        }, DispatcherPriority.Render);
    }

    public void Dispose()
    {
        if (_disposed) return;
        _disposed = true;
        try { _mp.Stop(); _mp.Dispose(); } catch { }
        if (_pinnedHandle.IsAllocated) _pinnedHandle.Free();
        _bitmap.Dispose();
    }
}
