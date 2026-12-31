import { request } from "./client";

// An Agora device of the signed-in account (ADR-194). Its token never reaches
// the browser: an approval answers a one-time code the client trades for it.
export interface AgoraDevice {
  id: string;
  org_id: string;
  label: string;
  created_at: string;
  // The instant its current token was given.
  issued_at: string;
  expires_at?: string;
  last_used_at?: string;
  // Whether the token works now. One that does not takes a new approval.
  active: boolean;
}

export interface AgoraDevices {
  devices: AgoraDevice[];
  // The organisations a device can be approved for.
  organizations: { id: string; name: string }[];
}

export interface AgoraApproval {
  code: string;
  expires_at: string;
}

export function listAgoraDevices(): Promise<AgoraDevices> {
  return request(`/me/agora/devices`);
}

export function approveAgoraDevice(approval: {
  org_id: string;
  code_challenge: string;
  label?: string;
  device_id?: string;
}): Promise<AgoraApproval> {
  return request(`/me/agora/devices`, { method: "POST", body: JSON.stringify(approval) });
}

export function revokeAgoraDevice(id: string): Promise<void> {
  return request(`/me/agora/devices/${encodeURIComponent(id)}`, { method: "DELETE" });
}
