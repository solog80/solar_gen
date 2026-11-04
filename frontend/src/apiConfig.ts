import { DeviceItem, TelemetryResponse } from './types';

export function getApiBaseUrl(): string {
  const envUrl = ((import.meta as any).env?.VITE_API_BASE_URL as string) || '';
  if (
    typeof window !== 'undefined' &&
    (window.location.hostname === 'localhost' || window.location.hostname === '127.0.0.1') &&
    envUrl
  ) {
    return envUrl;
  }
  const customUrl = localStorage.getItem('dash_api_base_url');
  if (customUrl) return customUrl;
  return envUrl || 'https://solar-analytics.solofx.net';
}

export function setApiBaseUrl(url: string): void {
  if (!url) {
    localStorage.removeItem('dash_api_base_url');
  } else {
    const clean = url.trim().endsWith('/') ? url.trim().slice(0, -1) : url.trim();
    localStorage.setItem('dash_api_base_url', clean);
  }
}

/**
 * Returns full API URL prepending API Base URL if set, or relative path if empty.
 * Example: getApiUrl('/api/auth/login')
 */
export function getApiUrl(path: string): string {
  const cleanPath = path.startsWith('/') ? path : `/${path}`;
  const baseUrl = getApiBaseUrl();
  if (!baseUrl) return cleanPath;
  const cleanBase = baseUrl.endsWith('/') ? baseUrl.slice(0, -1) : baseUrl;
  return `${cleanBase}${cleanPath}`;
}

/**
 * Resolves the specific home/site identifier for a device so individual homes
 * (such as Mutungo and Luzira, which share the 'Solo Solar Energy' Felicity plant)
 * stay cleanly separated.
 */
export function getDeviceHomeKey(dev: DeviceItem): string {
  const aliasLower = (dev.alias || '').toLowerCase();
  const plantLower = (dev.plant_name || '').toLowerCase();
  if (aliasLower.includes('mutungo')) return 'Mutungo';
  if (aliasLower.includes('luzira')) return 'Luzira';
  if (aliasLower.includes('omoro') || aliasLower.includes('delta') || plantLower.includes('omoro') || dev.sn === '220000000001013543') {
    return 'Omoro Premier';
  }
  if (aliasLower.includes('mubende') || aliasLower.includes('salt') || plantLower.includes('salt')) {
    return 'Salt Media';
  }
  return dev.plant_name || dev.alias || 'Solo Solar Energy';
}

export function matchesPlantFilter(dev: DeviceItem, plantFilter: string): boolean {
  if (!plantFilter || plantFilter.toLowerCase() === 'all') return true;
  const pfLower = plantFilter.trim().toLowerCase();
  const aliasLower = (dev.alias || '').toLowerCase();
  const plantLower = (dev.plant_name || '').toLowerCase();

  if (pfLower.includes('mutungo')) {
    return aliasLower.includes('mutungo');
  }
  if (pfLower.includes('luzira')) {
    return aliasLower.includes('luzira');
  }
  if (pfLower.includes('omoro') || pfLower.includes('delta')) {
    return plantLower.includes('omoro') || aliasLower.includes('omoro') || aliasLower.includes('delta') || dev.sn === '220000000001013543';
  }
  if (pfLower.includes('salt') || pfLower.includes('mubende')) {
    return plantLower.includes('salt') || aliasLower.includes('mubende') || aliasLower.includes('salt');
  }
  if (pfLower.includes('solo')) {
    return plantLower.includes('solo') || aliasLower.includes('mutungo') || aliasLower.includes('luzira');
  }
  return plantLower.includes(pfLower) || aliasLower.includes(pfLower);
}

export function filterTelemetryByPlant(
  t: TelemetryResponse | null,
  plantFilter: string
): TelemetryResponse | null {
  if (!t || !plantFilter || plantFilter.toLowerCase() === 'all') return t;

  const devices = (t.devices || []).filter((d) => matchesPlantFilter(d, plantFilter));

  let totalPV = 0;
  let totalPVCurrent = 0;
  let totalLoad = 0;
  let totalBatPower = 0;
  let totalGridPower = 0;
  let maxTemp = 0;
  const pvVoltList: number[] = [];
  const loadVoltList: number[] = [];
  const gridVoltList: number[] = [];
  const batVoltList: number[] = [];
  const bpSocList: number[] = [];
  const socList: number[] = [];

  for (const dev of devices) {
    if (dev.type !== 'BP') {
      totalPV += dev.pv_power_w || 0;
      totalLoad += dev.load_power_w || 0;
      totalBatPower += dev.battery_power_w || 0;
      totalGridPower += dev.grid_power_w || 0;
      totalPVCurrent += dev.pv_current_a || 0;
      if ((dev.pv_voltage_v || 0) > 0) pvVoltList.push(dev.pv_voltage_v!);
      if ((dev.load_voltage_v || 0) > 0) loadVoltList.push(dev.load_voltage_v!);
      if ((dev.grid_voltage_v || 0) > 0) gridVoltList.push(dev.grid_voltage_v!);
    }
    if ((dev.battery_voltage_v || 0) > 0) batVoltList.push(dev.battery_voltage_v!);
    if ((dev.temperature_c || 0) > maxTemp) maxTemp = dev.temperature_c!;
    if (dev.battery_soc_valid !== false && (dev.battery_soc || 0) > 0) {
      socList.push(dev.battery_soc);
      if (dev.type === 'BP' || dev.type === 'OG' || dev.type === 'HY') {
        bpSocList.push(dev.battery_soc);
      }
    }
  }

  const avg = (arr: number[]) => (arr.length > 0 ? arr.reduce((a, b) => a + b, 0) / arr.length : 0);

  let batPower = 0;
  let batStatus = 'Idle';
  if (Math.abs(totalBatPower) > 10) {
    batPower = Math.round(totalBatPower * 10) / 10;
    batStatus = totalBatPower < -10 ? 'Charging' : 'Discharging';
  } else {
    const netPower = totalPV + totalGridPower - totalLoad;
    if (netPower > 10) {
      batPower = -Math.round(netPower * 10) / 10;
      batStatus = 'Charging';
    } else if (netPower < -10) {
      batPower = Math.round(Math.abs(netPower) * 10) / 10;
      batStatus = 'Discharging';
    }
  }

  const primaryBp = devices.find(
    (d) => d.type === 'BP' && d.battery_soc_valid !== false && d.battery_soc > 0 && d.alias.toLowerCase().includes('1')
  ) || devices.find((d) => d.type === 'BP' && d.battery_soc_valid !== false && d.battery_soc > 0);

  const socValid = Boolean(primaryBp) || bpSocList.length > 0 || socList.length > 0;
  const socPercent = primaryBp
    ? primaryBp.battery_soc
    : bpSocList.length > 0
    ? Math.round(avg(bpSocList) * 10) / 10
    : socList.length > 0
    ? Math.round(avg(socList) * 10) / 10
    : 0;

  const gridVoltage = Math.round(avg(gridVoltList) * 10) / 10;
  const gridPower = Math.round(totalGridPower * 10) / 10;

  return {
    ...t,
    plant_info: {
      ...t.plant_info,
      name: plantFilter,
      total_devices: devices.length,
    },
    solar: {
      power_w: Math.round(totalPV * 10) / 10,
      voltage_v: Math.round(avg(pvVoltList) * 10) / 10,
      current_a: Math.round(totalPVCurrent * 10) / 10,
    },
    battery: {
      soc_percent: socPercent,
      soc_valid: socValid,
      power_w: batPower,
      voltage_v: Math.round(avg(batVoltList) * 100) / 100,
      status: batStatus,
    },
    load: {
      ...t.load,
      power_w: Math.round(totalLoad * 10) / 10,
      voltage_v: Math.round(avg(loadVoltList) * 10) / 10,
    },
    grid: {
      power_w: gridPower,
      voltage_v: gridVoltage,
      status: gridVoltage > 90 || gridPower > 0 ? 'Connected' : 'Disconnected',
    },
    system: {
      ...t.system,
      inverter_temp_c: maxTemp > 0 ? maxTemp : t.system?.inverter_temp_c || 36.5,
    },
    devices,
  };
}
