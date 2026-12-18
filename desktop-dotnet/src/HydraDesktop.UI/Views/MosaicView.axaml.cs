using Avalonia;
using Avalonia.Controls;
using Avalonia.Interactivity;
using Avalonia.Layout;
using Avalonia.Media;
using LibVLCSharp.Shared;
using HydraDesktop.Application.Services;
using HydraDesktop.Domain;
using HydraDesktop.UI.Controls;

namespace HydraDesktop.UI.Views;

public partial class MosaicView : UserControl, IDisposable
{
    private readonly CameraRegisterService _service;
    private readonly List<LibVlcBitmapPlayer> _players = [];
    private LibVLC? _libVlc;
    private MosaicGrid _grid = MosaicGrid.Grid2x2;
    private string? _focusedId;
    private string? _vlcError;

    public MosaicView(CameraRegisterService service)
    {
        _service = service;
        InitializeComponent();
        InitLibVlc();
        RenderMosaic();
    }

    private void InitLibVlc()
    {
        try
        {
            if (OperatingSystem.IsLinux())
            {
                const string linuxPlugins = "/usr/lib/x86_64-linux-gnu/vlc/plugins";
                if (Directory.Exists(linuxPlugins) && string.IsNullOrEmpty(Environment.GetEnvironmentVariable("VLC_PLUGIN_PATH")))
                    Environment.SetEnvironmentVariable("VLC_PLUGIN_PATH", linuxPlugins);
            }
            Core.Initialize();
            _libVlc = new LibVLC("--avcodec-hw=any", "--rtsp-tcp", "--network-caching=150", "--live-caching=150", "--aout=dummy", "--quiet");
        }
        catch (Exception ex)
        {
            _vlcError = $"LIBVLC INDISPONIVEL: {ex.Message}";
        }
    }

    private void RenderMosaic()
    {
        StopPlayers();
        MosaicUniformGrid.Children.Clear();

        var cameras = _service.ListCameras();
        var visible = MosaicLayout.VisibleCameras(cameras, _grid, _focusedId);
        var isFocused = !string.IsNullOrWhiteSpace(_focusedId);
        MosaicUniformGrid.Columns = isFocused ? 1 : (int)_grid;

        if (visible.Count == 0)
        {
            MosaicUniformGrid.Children.Add(new TextBlock
            {
                Text = "NENHUMA CAMERA CADASTRADA",
                Foreground = Brush.Parse("#8b94a0"),
                HorizontalAlignment = HorizontalAlignment.Center,
                VerticalAlignment = VerticalAlignment.Center
            });
            return;
        }

        foreach (var cam in visible)
        {
            var (url, prof) = cam.SelectUrlForProfile(isFocused);
            MosaicUniformGrid.Children.Add(BuildTile(cam, url, prof, isFocused));
        }
    }

    private Control BuildTile(CameraRegistration cam, string url, string prof, bool isFocused)
    {
        var grid = new Grid { RowDefinitions = new RowDefinitions("*,Auto"), Margin = new Thickness(4) };
        var lbl = new TextBlock
        {
            Text = $"{cam.StreamId} // {prof} // CONECTANDO",
            Foreground = Brushes.White,
            FontFamily = new FontFamily("JetBrains Mono, Consolas, monospace"),
            FontSize = 11,
            VerticalAlignment = VerticalAlignment.Center,
            TextTrimming = TextTrimming.CharacterEllipsis
        };

        if (_libVlc is not null)
        {
            try
            {
                var img = new Image { Stretch = Stretch.Uniform };
                var player = new LibVlcBitmapPlayer(_libVlc, url, img, st =>
                    lbl.Text = $"{cam.StreamId} // {prof} // {st}");
                _players.Add(player);
                Grid.SetRow(img, 0);
                grid.Children.Add(img);
            }
            catch (Exception ex)
            {
                var err = new TextBlock
                {
                    Text = $"ERRO VIDEO: {ex.Message}",
                    Foreground = Brush.Parse("#ff5e3a"),
                    HorizontalAlignment = HorizontalAlignment.Center,
                    VerticalAlignment = VerticalAlignment.Center,
                    TextWrapping = TextWrapping.Wrap
                };
                Grid.SetRow(err, 0);
                grid.Children.Add(err);
            }
        }
        else
        {
            var msg = new TextBlock
            {
                Text = _vlcError ?? "LIBVLC INDISPONIVEL",
                Foreground = Brush.Parse("#ff5e3a"),
                HorizontalAlignment = HorizontalAlignment.Center,
                VerticalAlignment = VerticalAlignment.Center,
                TextTrimming = TextTrimming.CharacterEllipsis
            };
            Grid.SetRow(msg, 0);
            grid.Children.Add(msg);
        }

        var hud = new Border
        {
            Background = Brush.Parse("#07080c"),
            BorderBrush = Brush.Parse("#262a34"),
            BorderThickness = new Thickness(0, 1, 0, 0),
            Padding = new Thickness(8, 4)
        };
        var hudGrid = new Grid { ColumnDefinitions = new ColumnDefinitions("*,Auto") };
        var btn = new Button
        {
            Content = isFocused ? "GRADE" : "1X1",
            Background = Brush.Parse("#ff5e3a"),
            Foreground = Brushes.White,
            Height = 22,
            Padding = new Thickness(8, 0),
            FontSize = 11
        };
        btn.Click += (_, _) =>
        {
            _focusedId = isFocused ? null : cam.StreamId;
            RenderMosaic();
        };
        Grid.SetColumn(lbl, 0);
        Grid.SetColumn(btn, 1);
        hudGrid.Children.Add(lbl);
        hudGrid.Children.Add(btn);
        hud.Child = hudGrid;

        Grid.SetRow(hud, 1);
        grid.Children.Add(hud);

        return new Border
        {
            Background = Brush.Parse("#0e1117"),
            BorderBrush = Brush.Parse("#262a34"),
            BorderThickness = new Thickness(1),
            CornerRadius = new CornerRadius(4),
            ClipToBounds = true,
            Child = grid
        };
    }

    private void StopPlayers()
    {
        foreach (var p in _players) p.Dispose();
        _players.Clear();
    }

    private void SetGrid(MosaicGrid g)
    {
        _grid = g;
        _focusedId = null;
        Btn1x1.Classes.Set("primary", g == MosaicGrid.Grid1x1);
        Btn1x1.Classes.Set("ghost", g != MosaicGrid.Grid1x1);
        Btn2x2.Classes.Set("primary", g == MosaicGrid.Grid2x2);
        Btn2x2.Classes.Set("ghost", g != MosaicGrid.Grid2x2);
        Btn3x3.Classes.Set("primary", g == MosaicGrid.Grid3x3);
        Btn3x3.Classes.Set("ghost", g != MosaicGrid.Grid3x3);
        Btn4x4.Classes.Set("primary", g == MosaicGrid.Grid4x4);
        Btn4x4.Classes.Set("ghost", g != MosaicGrid.Grid4x4);
        RenderMosaic();
    }

    private void OnGrid1x1(object? s, RoutedEventArgs e) => SetGrid(MosaicGrid.Grid1x1);
    private void OnGrid2x2(object? s, RoutedEventArgs e) => SetGrid(MosaicGrid.Grid2x2);
    private void OnGrid3x3(object? s, RoutedEventArgs e) => SetGrid(MosaicGrid.Grid3x3);
    private void OnGrid4x4(object? s, RoutedEventArgs e) => SetGrid(MosaicGrid.Grid4x4);
    private void OnRefresh(object? s, RoutedEventArgs e) => RenderMosaic();

    public void Dispose()
    {
        StopPlayers();
        _libVlc?.Dispose();
    }
}
