export const LOCALES = {
  pt: {
    tab_mosaic: 'MOSAICO',
    tab_cameras: 'CAMERAS',
    tab_storage: 'STORAGE',
    tab_cluster: 'CLUSTER',
    wsp_engine_note: 'WSP BINARIO + W3C WEBCODECS (DECODE NA GPU DO CLIENTE)',
    refresh: 'ATUALIZAR',
    cam_add_title: 'PROBE E REGISTRO DE CAMERA',
    protocol: 'PROTOCOLO',
    host_ip: 'IP / HOST',
    port: 'PORTA',
    username: 'USUARIO',
    password: 'SENHA',
    probe: 'PROBE',
    onvif_scan: 'ONVIF SCAN',
    save: 'SALVAR',
    delete: 'REMOVER',
    cam_list_title: 'FLUXOS REGISTRADOS',
    storage_cfg_title: 'MODO DE ARQUIVO E PARIDADE',
    archive_mode: 'MODO',
    retention_days: 'RETENCAO (DIAS)',
    run_cleaner: 'LIMPAR AGORA',
    rebuild_parity: 'REBUILD XOR',
    disks_title: 'DISCOS DO RECORDING SERVER',
    pair_title: 'PAREAMENTO NATS E DESCOBERTA 40400/UDP',
    udp_discover: 'DESCOBRIR LAN (40400/UDP)',
    nodes_title: 'SERVIDORES DO CLUSTER',
    playback_title: 'GRAVACOES',
    export_clip: 'BAIXAR TRECHO',
    close_playback: 'TIRAR GRAVACAO',
    no_streams: 'NENHUM FLUXO REGISTRADO. ADICIONE NA ABA CAMERAS.',
    unsupported_h265: 'NAVEGADOR NAO SUPORTA H.265',
    unsupported_webcodecs: 'NAVEGADOR NAO SUPORTA WEBCODECS',
    waiting_frames: 'AGUARDANDO KEYFRAME WSP...',
    open_playback: 'GRAVACOES',
    maximize: '1X1'
  },
  en: {
    tab_mosaic: 'MOSAIC',
    tab_cameras: 'CAMERAS',
    tab_storage: 'STORAGE',
    tab_cluster: 'CLUSTER',
    wsp_engine_note: 'WSP BINARY + W3C WEBCODECS (CLIENT GPU DECODE)',
    refresh: 'REFRESH',
    cam_add_title: 'CAMERA PROBE AND REGISTRATION',
    protocol: 'PROTOCOL',
    host_ip: 'IP / HOST',
    port: 'PORT',
    username: 'USERNAME',
    password: 'PASSWORD',
    probe: 'PROBE',
    onvif_scan: 'ONVIF SCAN',
    save: 'SAVE',
    delete: 'REMOVE',
    cam_list_title: 'REGISTERED STREAMS',
    storage_cfg_title: 'ARCHIVE MODE AND PARITY',
    archive_mode: 'MODE',
    retention_days: 'RETENTION (DAYS)',
    run_cleaner: 'RUN CLEANER',
    rebuild_parity: 'REBUILD XOR',
    disks_title: 'RECORDING SERVER DISKS',
    pair_title: 'NATS PAIRING AND 40400/UDP DISCOVERY',
    udp_discover: 'DISCOVER LAN (40400/UDP)',
    nodes_title: 'CLUSTER SERVERS',
    playback_title: 'RECORDINGS',
    export_clip: 'DOWNLOAD CLIP',
    close_playback: 'CLOSE PLAYBACK',
    no_streams: 'NO STREAMS REGISTERED. ADD ONE IN THE CAMERAS TAB.',
    unsupported_h265: 'BROWSER DOES NOT SUPPORT H.265',
    unsupported_webcodecs: 'BROWSER DOES NOT SUPPORT WEBCODECS',
    waiting_frames: 'WAITING FOR WSP KEYFRAME...',
    open_playback: 'RECORDINGS',
    maximize: '1X1'
  },
  es: {
    tab_mosaic: 'MOSAICO',
    tab_cameras: 'CAMARAS',
    tab_storage: 'STORAGE',
    tab_cluster: 'CLUSTER',
    wsp_engine_note: 'WSP BINARIO + W3C WEBCODECS (DECODIFICACION EN GPU CLIENTE)',
    refresh: 'ACTUALIZAR',
    cam_add_title: 'PROBE Y REGISTRO DE CAMARA',
    protocol: 'PROTOCOLO',
    host_ip: 'IP / HOST',
    port: 'PUERTO',
    username: 'USUARIO',
    password: 'CONTRASENA',
    probe: 'PROBE',
    onvif_scan: 'ONVIF SCAN',
    save: 'GUARDAR',
    delete: 'ELIMINAR',
    cam_list_title: 'FLUJOS REGISTRADOS',
    storage_cfg_title: 'MODO DE ARCHIVO Y PARIDAD',
    archive_mode: 'MODO',
    retention_days: 'RETENCION (DIAS)',
    run_cleaner: 'LIMPIAR AHORA',
    rebuild_parity: 'REBUILD XOR',
    disks_title: 'DISCOS DEL RECORDING SERVER',
    pair_title: 'EMPAREJAMIENTO NATS Y DESCUBRIMIENTO 40400/UDP',
    udp_discover: 'DESCUBRIR LAN (40400/UDP)',
    nodes_title: 'SERVIDORES DEL CLUSTER',
    playback_title: 'GRABACIONES',
    export_clip: 'DESCARGAR CLIP',
    close_playback: 'CERRAR GRABACION',
    no_streams: 'SIN FLUJOS REGISTRADOS. AGREGUE UNO EN CAMARAS.',
    unsupported_h265: 'EL NAVEGADOR NO SOPORTA H.265',
    unsupported_webcodecs: 'EL NAVEGADOR NO SOPORTA WEBCODECS',
    waiting_frames: 'ESPERANDO KEYFRAME WSP...',
    open_playback: 'GRABACIONES',
    maximize: '1X1'
  }
};

let activeLang = localStorage.getItem('hydra_lang') || 'pt';

export function setLang(lang) {
  if (LOCALES[lang]) {
    activeLang = lang;
    localStorage.setItem('hydra_lang', lang);
  }
}

export function getLang() {
  return activeLang;
}

export function t(key) {
  return (LOCALES[activeLang] && LOCALES[activeLang][key]) || LOCALES.pt[key] || key;
}
