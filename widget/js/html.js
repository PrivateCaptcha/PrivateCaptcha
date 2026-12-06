'use strict';

import { ProgressRing } from './progress.js';
import { SafeHTMLElement } from "./utils.js";
import styles from "./styles.css" with { type: 'css' };
import { appendBranding, brandingStyles } from './branding.js';
import * as i18n from './strings.js';
import * as errors from './errors.js';

if (typeof window !== "undefined" && window.customElements && !window.customElements.get('progress-ring')) {
    window.customElements.define('progress-ring', ProgressRing);
}

export const STATE_EMPTY = 'empty';
export const STATE_ERROR = 'error';
export const STATE_LOADING = 'loading';
export const STATE_READY = 'ready';
export const STATE_IN_PROGRESS = 'inprogress';
export const STATE_VERIFIED = 'verified';
export const STATE_INVALID = 'invalid';

export const DISPLAY_POPUP = 'popup';
const DISPLAY_HIDDEN = 'hidden';
export const DISPLAY_WIDGET = 'widget';

const CHECKBOX_ID = 'pc-checkbox';
const PROGRESS_ID = 'pc-progress';
const DEBUG_ID = 'pc-debug';
const DEBUG_ERROR_CLASS = 'warn';
const DEBUG_NOTICE_CLASS = 'notice';
const DEBUG_TOOLTIP_CLASS = 'tooltip';
// The checked CustomEvent is untrusted even for real clicks; retain its native source privately.
const checkedEventSources = new WeakMap();

export function getCheckedEventSource(event) {
    return checkedEventSources.get(event) || event;
}

/**
 * Module-local so callers cannot manufacture trusted provenance through the element.
 * @param {Event} event
 */
function onCheckboxClicked(event) {
    event.preventDefault();
    if (this._debug) {
        console.debug("[privatecaptcha][progress] checkbox was clicked");
    }
    if (event.target.checked) {
        const checkEvent = new CustomEvent("privatecaptcha:checked", {
            bubbles: true,
            composed: true
        });

        checkedEventSources.set(checkEvent, getCheckedEventSource(event));
        this.dispatchEvent(checkEvent);
    } else {
        console.warn('[privatecaptcha][progress] checkbox was unchecked');
    }
}

function logMousePressure(event) {
    if (event.isTrusted && event.pointerType === 'mouse' && event.button === 0) {
        console.debug(`[privatecaptcha][progress] checkbox mouse pointerdown pressure=${event.pressure}`);
    }
}

function bindCheckboxEvents(element) {
    const checkboxEl = element._root.getElementById(CHECKBOX_ID);
    if (!checkboxEl) {
        console.warn('[privatecaptcha][progress] checkbox not found in the Shadow DOM');
        return;
    }

    if (element._debug) {
        checkboxEl.addEventListener('pointerdown', logMousePressure, { passive: true });
        const labels = checkboxEl.labels || [];
        for (let i = 0; i < labels.length; i++) {
            labels[i].addEventListener('pointerdown', logMousePressure, { passive: true });
        }
    }

    let clickEvent;
    // A script-triggered click can produce a trusted change event.
    checkboxEl.addEventListener('click', (event) => { clickEvent = event; });
    checkboxEl.addEventListener('change', (event) => {
        if (clickEvent && !clickEvent.defaultPrevented) {
            checkedEventSources.set(event, clickEvent);
        }
        clickEvent = null;
        onCheckboxClicked.call(element, event);
    });
}

const verifiedSVG = `<svg class="verified" xmlns="http://www.w3.org/2000/svg" viewBox="0 0 154 154">
<g fill="none"><circle cx="77" cy="77" r="76"></circle>
<polyline class="st0" stroke-width="12" points="43.5,77.8 63.7,97.9 112.2,49.4" style="stroke-dasharray:100px, 100px; stroke-dashoffset: 200px;"/></g>
</svg>`;

function htmlToElement(html) {
    const template = document.createElement('template');
    template.innerHTML = html.trim();
    return template.content.firstChild;
}

function checkbox(cls) {
    const el = document.createElement('input');
    el.type = 'checkbox';
    el.id = CHECKBOX_ID;
    el.className = cls;
    el.required = true;
    return el;
}

function label(text, forElement) {
    const el = document.createElement('label');
    el.htmlFor = forElement;
    el.textContent = text;
    return el;
}

function progressRing() {
    const el = document.createElement('progress-ring');
    el.id = PROGRESS_ID;
    el.setAttribute('stroke', '12');
    el.setAttribute('progress', '0');
    return el;
}

function progressLabel(text) {
    const el = label(text, PROGRESS_ID);
    const dots = document.createElement('span');
    dots.className = 'dots';
    for (let i = 0; i < 3; i++) {
        const dot = document.createElement('span');
        dot.textContent = '.';
        dots.appendChild(dot);
    }
    el.appendChild(dots);
    return el;
}

/**
 * @param {string} text - The debug text to display
 * @param {boolean} isError - Whether this is an error state
 * @param {string|null} internalError - Optional internal error message for tooltip
 * @returns {HTMLElement} The debug span element
 */
function debugSpan(text, isError, internalError) {
    const el = document.createElement('span');
    el.id = DEBUG_ID;
    if (isError) { el.classList.add(DEBUG_ERROR_CLASS); }

    if (internalError) {
        el.classList.add(DEBUG_TOOLTIP_CLASS);
        el.title = internalError;
    }

    el.textContent = text;
    return el;
}

/**
 * @param {number} code
 * @param {Object<string, string>} strings
 * @returns {string} error message
 */
function errorDescription(code, strings) {
    switch (code) {
        case errors.ERROR_NO_ERROR:
            return '';
        case errors.ERROR_NOT_CONFIGURED:
            return strings[i18n.INCOMPLETE];
        case errors.ERROR_ZERO_PUZZLE:
            return strings[i18n.TESTING];
        default:
            return strings[i18n.ERROR];
    }
}

export class CaptchaElement extends SafeHTMLElement {
    constructor() {
        super();

        this._state = '';
        this._root = this.attachShadow({ mode: 'open' });

        this._debug = false;
        this._error = null;
        this._internalError = null;
        this._notice = null;
        this._displayMode = DISPLAY_HIDDEN;
        this._strings = i18n.STRINGS.en;
        this._themeObserver = null;

        // Add CSS
        const sheet = new CSSStyleSheet();
        sheet.replaceSync(styles + brandingStyles);
        this._root.adoptedStyleSheets = [sheet];
        this._overridesSheet = null;
    }

    update() {
        this._debug = this.getAttribute('debug');
        this._error = null;
        this._internalError = null;
        this._displayMode = this.getAttribute('display-mode');
        const lang = this.getAttribute('lang');
        let locale = (lang || '').split('-')[0].toLowerCase();
        if (!Object.hasOwn(i18n.STRINGS, locale)) {
            console.warn(`[privatecaptcha][progress] Localization not found. lang=${lang}`);
            locale = 'en';
        }
        this._strings = i18n.getStringSet(locale, this.getAttribute('data-string-set'));

        // add CSS overrides
        const extraStyles = this.getAttribute('extra-styles');
        this.updateStyles(extraStyles);

    }

    connectedCallback() {
        this.update();

        const host = this.parentElement;
        if (host) {
            this._themeObserver = new this.ownerDocument.defaultView.MutationObserver(() => {
                this.setAttribute('theme', host.dataset.theme || 'light');
            });
            this._themeObserver.observe(host, { attributes: true, attributeFilter: ['data-theme'] });
        }

        // init
        const canShow = (this._displayMode == DISPLAY_WIDGET);
        this.setState(STATE_EMPTY, canShow);
    }

    disconnectedCallback() {
        if (this._themeObserver) { this._themeObserver.disconnect(); }
    }

    /**
     * @param {string} state
     * @param {boolean} canShow
     * @returns {boolean} if changed
     */
    setState(state, canShow) {
        if (state == this._state) {
            console.debug('[privatecaptcha][progress] already in this state: ' + state);
            if (DISPLAY_POPUP === this._displayMode) {
                this._syncHostClass(canShow);
            }
            return false;
        }

        if (this._debug) { console.debug(`[privatecaptcha][progress] change state. old=${this._state} new=${state}`); }

        this.render(state, canShow);
        this._state = state;
        this.setAttribute('data-state', state);

        return true;
    }

    /**
     * Rebuilds the widget UI inside the shadow DOM based on the given state and
     * visibility settings. This updates the interactive area contents, applies
     * host element CSS classes (including popup-related behavior), and binds
     * the checkbox event handler when needed.
     *
     * @param {string} state - The new widget state (for example, empty, loading, or error).
     * @param {boolean} canShow - Whether the widget is allowed to be shown / expanded to the user.
     * @returns {void}
     */
    render(state, canShow) {
        const activeArea = document.createElement('div');
        activeArea.className = 'pc-interactive-area';
        let bindCheckEvent = false;
        let showPopupIfNeeded = false;
        const strings = this._strings;

        switch (state) {
            case STATE_EMPTY:
                bindCheckEvent = true;
                activeArea.appendChild(checkbox(''));
                activeArea.appendChild(label(strings[i18n.CLICK_TO_VERIFY], CHECKBOX_ID));
                break;
            case STATE_LOADING:
                bindCheckEvent = true;
                activeArea.appendChild(checkbox('loading'));
                activeArea.appendChild(label(strings[i18n.CLICK_TO_VERIFY], CHECKBOX_ID));
                break;
            case STATE_READY:
                bindCheckEvent = true;
                activeArea.appendChild(checkbox('ready'));
                activeArea.appendChild(label(strings[i18n.CLICK_TO_VERIFY], CHECKBOX_ID));
                showPopupIfNeeded = canShow;
                break;
            case STATE_IN_PROGRESS:
                activeArea.appendChild(progressRing());
                activeArea.appendChild(progressLabel(strings[i18n.VERIFYING]));
                showPopupIfNeeded = canShow;
                break;
            case STATE_VERIFIED:
                activeArea.appendChild(htmlToElement(verifiedSVG));
                activeArea.appendChild(label(strings[i18n.SUCCESS], PROGRESS_ID));
                showPopupIfNeeded = canShow;
                break;
            case STATE_INVALID:
                activeArea.appendChild(checkbox('invalid'));
                activeArea.appendChild(label(strings[i18n.UNAVAILABLE], CHECKBOX_ID));
                break;
            case STATE_ERROR:
                bindCheckEvent = true;
                activeArea.appendChild(checkbox('error'));
                activeArea.appendChild(label(strings[i18n.ERROR], CHECKBOX_ID));
                showPopupIfNeeded = canShow;
                break;
            default:
                console.error(`[privatecaptcha][progress] unknown state: ${state}`);
                break;
        }

        if (this._debug || this._error || this._notice) {
            if (this._error) {
                const text = errorDescription(this._error, strings);
                activeArea.appendChild(debugSpan(text, this._error, (this._debug && this._error) ? this._internalError : null));
            } else if (this._notice) {
                const noticeSpan = debugSpan(strings[i18n.NOTICE], false, this._notice);
                noticeSpan.classList.add(DEBUG_NOTICE_CLASS);
                activeArea.appendChild(noticeSpan);
            } else {
                activeArea.appendChild(debugSpan(`[${state}]`, false, null /*internal error*/));
            }
        }

        this._syncHostClass(showPopupIfNeeded);

        const widget = document.createElement('div');
        widget.className = 'pc-captcha-widget';
        widget.appendChild(activeArea);
        appendBranding(widget);

        this._root.replaceChildren(widget);

        if (bindCheckEvent) { bindCheckboxEvents(this); }
    }

    _syncHostClass(showPopupIfNeeded) {
        let hostClass = '';
        switch (this._displayMode) {
            case DISPLAY_HIDDEN:
                hostClass = 'hidden';
                break;
            case DISPLAY_POPUP:
                hostClass = showPopupIfNeeded ? 'floating' : 'hidden';
                break;
            case DISPLAY_WIDGET:
                break;
        }

        this.classList.remove('hidden', 'floating');
        if (hostClass) { this.classList.add(hostClass); }
    }

    /**
     * @param {number} percent
     */
    setProgress(percent) {
        if (STATE_IN_PROGRESS == this._state) {
            const progressBar = this._root.getElementById(PROGRESS_ID);
            if (progressBar) {
                progressBar.setProgress(percent);
            } else {
                console.warn('[privatecaptcha][progress] progress element not found');
            }
        } else {
            if (this._debug) {
                console.debug(`[privatecaptcha][progress] skipping updating progress when not in progress. state=${this._state}`);
            }
        }
    }

    /**
     * @param {number} value
     * @param {string} internalError
     * @param {string|null} [notice]
     */
    setError(value, internalError, notice) {
        this._error = value;
        this._internalError = internalError;
        this._notice = notice || null;
    }

    /**
     * @param {string} text
     * @param {boolean} error
     */
    setDebugText(text, error) {
        const debugElement = this._root.getElementById(DEBUG_ID);
        if (debugElement) {
            let debugText = '';
            if (this._error) {
                debugText = errorDescription(this._error, this._strings);
            } else if (this._notice) {
                debugText = this._strings[i18n.NOTICE];
            } else {
                debugText = `[${text}]`;
            }
            debugElement.textContent = debugText;
            if (error || this._error) {
                debugElement.classList.add(DEBUG_ERROR_CLASS);
            } else {
                debugElement.classList.remove(DEBUG_ERROR_CLASS);
            }
        }
    }

    static get observedAttributes() {
        return ['state', 'progress', 'extra-styles'];
    }

    updateStyles(newStyles) {
        const baseSheets = this._root.adoptedStyleSheets.filter(
            sheet => sheet !== this._overridesSheet
        );

        if (newStyles) {
            const cssText = `@layer custom { :host { ${newStyles} } }`;
            if (!this._overridesSheet) {
                this._overridesSheet = new CSSStyleSheet();
            }
            this._overridesSheet.replaceSync(cssText);
            this._root.adoptedStyleSheets = [...baseSheets, this._overridesSheet];
        } else {
            this._overridesSheet = null;
            this._root.adoptedStyleSheets = baseSheets;
        }
    }

    /**
     * @param {string} name
     * @param {string} oldValue
     * @param {string} newValue
     */
    attributeChangedCallback(name, oldValue, newValue) {
        if (oldValue === newValue) { return; }

        switch (name) {
            case 'progress':
                const progressValue = newValue !== null ? Number.parseFloat(newValue) : Number.NaN;
                if (!Number.isNaN(progressValue)) {
                    this.setProgress(progressValue);
                }
                break;
            case 'extra-styles':
                this.updateStyles(newValue);
                break;
        };
    }
}
