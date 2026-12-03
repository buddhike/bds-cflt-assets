/** sentence capitalises the first letter, for a server message that starts in lower case. */
export const sentence = (s: string) => s.charAt(0).toUpperCase() + s.slice(1);

/** shortTime shows a timestamp from the server as the viewer's local time of day. */
export function shortTime(iso: string): string {
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? '' : d.toLocaleTimeString(undefined, {hour: '2-digit', minute: '2-digit', second: '2-digit'});
}

/** clinicTime shows an appointment time from the server, which is the clinic's clock (UTC). */
export const clinicTime = (scheduledAt: string) => `${scheduledAt.replace('T', ' ')} UTC`;
