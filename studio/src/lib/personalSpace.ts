// A personal space is stored as an organization wrapping one team. The studio
// shows it as one thing, under the name the server words for the reader:
// "Personal space" for its owner, whose it is for anybody else.

/** What an organization is called on screen. */
export function orgLabel(org: { name: string; display_name?: string }): string {
  return org.display_name || org.name;
}

/** Who else is in a personal space, as far as the server could tell. */
export function personalSpaceAudience(org: { org_role: string; only_member?: boolean }): string {
  return org.only_member ? "Only you" : org.org_role || "member";
}
