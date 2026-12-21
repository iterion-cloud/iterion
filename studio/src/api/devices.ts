// Remembered-device REST client. Mirrors pkg/server/device_routes.go.
import { apiDelete, apiGet } from "./typed";

export interface RememberedDevice {
  id: string;
  created_at: string;
  last_seen_at: string;
  expires_at: string;
  network?: string;
  user_agent?: string;
}

export async function listRememberedDevices(): Promise<RememberedDevice[]> {
  const r = await apiGet("/api/me/devices");
  return (r as { devices?: RememberedDevice[] }).devices ?? [];
}

export function revokeRememberedDevice(id: string): Promise<unknown> {
  return apiDelete("/api/me/devices/{id}", { params: { id } });
}

export function revokeRememberedDevices(): Promise<unknown> {
  return apiDelete("/api/me/devices");
}
