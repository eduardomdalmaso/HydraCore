using System.Globalization;
using Avalonia.Controls;
using Avalonia.Interactivity;
using HydraDesktop.Application.Services;
using HydraDesktop.Domain;

namespace HydraDesktop.UI.Views;

public partial class CameraRegisterView : UserControl
{
    private readonly CameraRegisterService _service;
    private IReadOnlyList<CameraRegistration> _allCameras = [];
    private IReadOnlyList<OnvifDeviceCandidate> _discovered = [];
    private string? _editingOriginalId;

    public CameraRegisterView(CameraRegisterService service)
    {
        _service = service;
        InitializeComponent();
        ReloadList();
    }

    private void ReloadList()
    {
        _allCameras = _service.ListCameras();
        ApplyFilter();
    }

    private void ApplyFilter()
    {
        var q = (SearchInput.Text ?? string.Empty).Trim();
        var filtered = _allCameras
            .Where(c => string.IsNullOrEmpty(q) ||
                        c.StreamId.Contains(q, StringComparison.OrdinalIgnoreCase) ||
                        c.Name.Contains(q, StringComparison.OrdinalIgnoreCase))
            .Select(c => new CameraListRow(c))
            .ToList();
        CameraListBox.ItemsSource = filtered;
    }

    private void OnSearchChanged(object? sender, TextChangedEventArgs e) => ApplyFilter();

    private void OnNewClick(object? sender, RoutedEventArgs e)
    {
        _editingOriginalId = null;
        DetailTitle.Text = "NOVA CAMERA";
        FieldId.Text = string.Empty;
        FieldName.Text = string.Empty;
        FieldMainUrl.Text = string.Empty;
        FieldSubUrl.Text = string.Empty;
        FieldFps.Text = "15";
        RtmpId.Text = string.Empty;
        BtnDeleteCam.IsVisible = false;
        CameraListBox.SelectedItem = null;
        FeedbackLabel.Text = "MODO CRIACAO";
    }

    private void OnCameraSelected(object? sender, SelectionChangedEventArgs e)
    {
        if (CameraListBox.SelectedItem is not CameraListRow row) return;
        var c = row.Camera;
        _editingOriginalId = c.StreamId;
        DetailTitle.Text = $"ALTERAR CAMERA // {c.StreamId}";
        FieldId.Text = c.StreamId;
        FieldName.Text = c.Name;
        FieldMainUrl.Text = c.SourceUrl;
        FieldSubUrl.Text = c.SubstreamUrl;
        FieldFps.Text = c.IngestFps.ToString(CultureInfo.InvariantCulture);
        RtmpId.Text = c.StreamId;
        BtnDeleteCam.IsVisible = true;
        SwitchTab(c.Protocol == StreamProtocol.Rtmp ? "rtmp" : "rtsp");
        FeedbackLabel.Text = $"MODO EDICAO: {c.StreamId}";
    }

    private void OnSaveRtspClick(object? sender, RoutedEventArgs e)
    {
        try
        {
            var fps = double.TryParse(FieldFps.Text, CultureInfo.InvariantCulture, out var f) ? f : 15.0;
            var cam = new CameraRegistration(
                FieldId.Text ?? string.Empty,
                FieldName.Text ?? string.Empty,
                FieldMainUrl.Text ?? string.Empty,
                FieldSubUrl.Text ?? string.Empty,
                fps,
                StreamProtocol.Rtsp);

            if (_editingOriginalId is null)
            {
                _service.CreateCamera(cam);
                FeedbackLabel.Text = $"CAMERA CRIADA: {cam.StreamId}";
            }
            else
            {
                _service.UpdateCamera(_editingOriginalId, cam);
                FeedbackLabel.Text = $"CAMERA ALTERADA: {cam.StreamId}";
            }

            _editingOriginalId = cam.StreamId.Trim().Replace(' ', '_');
            BtnDeleteCam.IsVisible = true;
            ReloadList();
        }
        catch (Exception ex) { FeedbackLabel.Text = ex.Message; }
    }

    private void OnDeleteClick(object? sender, RoutedEventArgs e)
    {
        if (_editingOriginalId is null) return;
        try
        {
            var deleted = _editingOriginalId;
            _service.DeleteCamera(deleted);
            OnNewClick(null, new RoutedEventArgs());
            ReloadList();
            FeedbackLabel.Text = $"CAMERA DELETADA: {deleted}";
        }
        catch (Exception ex) { FeedbackLabel.Text = ex.Message; }
    }

    private async void OnScanOnvifClick(object? sender, RoutedEventArgs e)
    {
        FeedbackLabel.Text = "ESCANEANDO REDE ONVIF...";
        try
        {
            _discovered = await _service.DiscoverOnvifAsync();
            OnvifListBox.ItemsSource = _discovered.Select(d => $"{d.Ip} // {d.XAddr}").ToList();
            FeedbackLabel.Text = $"{_discovered.Count} DISPOSITIVOS ONVIF ENCONTRADOS";
        }
        catch (Exception ex) { FeedbackLabel.Text = ex.Message; }
    }

    private void OnOnvifDeviceSelected(object? sender, SelectionChangedEventArgs e)
    {
        var idx = OnvifListBox.SelectedIndex;
        if (idx < 0 || idx >= _discovered.Count) return;
        var dev = _discovered[idx];
        OnvifIp.Text = string.IsNullOrWhiteSpace(dev.XAddr) ? dev.Ip : dev.XAddr;
        FeedbackLabel.Text = $"SELECIONADO: {dev.Ip}";
    }

    private async void OnProbeOnvifClick(object? sender, RoutedEventArgs e) => await ProbeOnvifAsync(saveDirect: false);
    private async void OnSaveOnvifClick(object? sender, RoutedEventArgs e) => await ProbeOnvifAsync(saveDirect: true);

    private async Task ProbeOnvifAsync(bool saveDirect)
    {
        try
        {
            var dev = await _service.ProbeOnvifAsync(
                OnvifIp.Text ?? string.Empty,
                OnvifUser.Text ?? string.Empty,
                OnvifPass.Text ?? string.Empty);

            if (!saveDirect)
            {
                FieldMainUrl.Text = dev.RtspUrl;
                FieldSubUrl.Text = dev.SubstreamUrl;
                if (string.IsNullOrWhiteSpace(FieldName.Text)) FieldName.Text = dev.Name;
                SwitchTab("rtsp");
                FeedbackLabel.Text = "PERFIS ONVIF CARREGADOS";
                return;
            }

            var sid = string.IsNullOrWhiteSpace(FieldId.Text)
                ? $"onvif_{dev.Ip.Replace('.', '_').Replace(':', '_').Replace('/', '_')}"
                : FieldId.Text!;
            var cam = new CameraRegistration(sid, dev.Name, dev.RtspUrl, dev.SubstreamUrl, 15.0, StreamProtocol.Onvif);
            if (_editingOriginalId is null) _service.CreateCamera(cam);
            else _service.UpdateCamera(_editingOriginalId, cam);

            _editingOriginalId = cam.StreamId;
            BtnDeleteCam.IsVisible = true;
            ReloadList();
            FeedbackLabel.Text = $"CAMERA ONVIF SALVA: {cam.StreamId}";
        }
        catch (Exception ex) { FeedbackLabel.Text = ex.Message; }
    }

    private void OnSaveRtmpClick(object? sender, RoutedEventArgs e)
    {
        try
        {
            var url = _service.RegisterRtmp(
                RtmpId.Text ?? string.Empty,
                FieldName.Text ?? string.Empty,
                RtmpHost.Text ?? "127.0.0.1",
                _editingOriginalId);
            _editingOriginalId = RtmpId.Text?.Trim().Replace(' ', '_');
            BtnDeleteCam.IsVisible = true;
            ReloadList();
            FeedbackLabel.Text = $"RTMP SALVO: {url}";
        }
        catch (Exception ex) { FeedbackLabel.Text = ex.Message; }
    }

    private void OnShowRtspTab(object? sender, RoutedEventArgs e) => SwitchTab("rtsp");
    private void OnShowOnvifTab(object? sender, RoutedEventArgs e) => SwitchTab("onvif");
    private void OnShowRtmpTab(object? sender, RoutedEventArgs e) => SwitchTab("rtmp");

    private void SwitchTab(string tab)
    {
        PanelRtsp.IsVisible = tab == "rtsp";
        PanelOnvif.IsVisible = tab == "onvif";
        PanelRtmp.IsVisible = tab == "rtmp";
        BtnTabRtsp.Classes.Set("primary", tab == "rtsp");
        BtnTabRtsp.Classes.Set("ghost", tab != "rtsp");
        BtnTabOnvif.Classes.Set("primary", tab == "onvif");
        BtnTabOnvif.Classes.Set("ghost", tab != "onvif");
        BtnTabRtmp.Classes.Set("primary", tab == "rtmp");
        BtnTabRtmp.Classes.Set("ghost", tab != "rtmp");
    }

    private sealed class CameraListRow(CameraRegistration cam)
    {
        public CameraRegistration Camera { get; } = cam;
        public override string ToString()
        {
            var tag = string.IsNullOrWhiteSpace(Camera.SubstreamUrl) ? "MAIN" : "MAIN+SUB";
            return $"{Camera.StreamId}  [{tag}]  -  {Camera.Name}";
        }
    }
}
