// Minimal ambient typings for noVNC (@novnc/novnc, MPL-2.0), the in-browser RFB
// (VNC) client behind the native VM console. The package ships no .d.ts; only the
// surface the console panel uses is declared (see docs/API.md of the package).

declare module "@novnc/novnc/core/rfb.js" {
  export interface RFBOptions {
    /** Share the session with other viewers (ClientInit shared flag). Default true. */
    shared?: boolean;
    credentials?: { username?: string; password?: string; target?: string };
    /** WebSocket subprotocols to offer. */
    wsProtocols?: string[];
  }

  export default class RFB extends EventTarget {
    constructor(target: HTMLElement, urlOrChannel: string | WebSocket, options?: RFBOptions);

    viewOnly: boolean;
    focusOnClick: boolean;
    clipViewport: boolean;
    dragViewport: boolean;
    /** Scale the remote screen to fit the target element. */
    scaleViewport: boolean;
    /** Ask the server to resize the remote screen to the target element. */
    resizeSession: boolean;
    showDotCursor: boolean;
    background: string;
    qualityLevel: number;
    compressionLevel: number;

    disconnect(): void;
    sendCredentials(credentials: { username?: string; password?: string; target?: string }): void;
    sendKey(keysym: number, code: string | null, down?: boolean): void;
    sendCtrlAltDel(): void;
    focus(options?: FocusOptions): void;
    blur(): void;
    /** Hand text to the remote clipboard (the guest pastes it itself). */
    clipboardPasteFrom(text: string): void;
  }
}
