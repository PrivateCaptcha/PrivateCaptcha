'use strict';

import { getPuzzle, Puzzle } from './puzzle.js'
import { WorkersPool } from './workerspool.js'
import { CaptchaElement, getCheckedEventSource, STATE_EMPTY, STATE_ERROR, STATE_READY, STATE_IN_PROGRESS, STATE_VERIFIED, STATE_LOADING, STATE_INVALID, DISPLAY_POPUP, DISPLAY_WIDGET } from './html.js';
import * as errors from './errors.js';

if (typeof window !== "undefined" && window.customElements && !window.customElements.get('private-captcha')) {
    window.customElements.define('private-captcha', CaptchaElement);
}

const PUZZLE_ENDPOINT_URL = 'https://api.privatecaptcha.com/puzzle';
const PUZZLE_EU_ENDPOINT_URL = 'https://api.eu.privatecaptcha.com/puzzle';
const PUZZLE_EXPIRATION_GRACE_MILLIS = 5000;
const CUSTOM_DETECTION_TIMEOUT_MILLIS = 500;
export const RECAPTCHA_COMPAT = 'recaptcha';
// Private per-widget state without exposing flags or using class-private syntax.
const activationStates = new WeakMap();


/**
 * @param {HTMLElement} element
 * @returns {HTMLFormElement | null}
 */
function findParentFormElement(element) {
    while (element && element.tagName !== 'FORM') {
        element = element.parentElement;
    }
    return element;
}

function recordActivation(widget, event) {
    const activation = activationStates.get(widget);
    if (activation.requiresTrustedActivation && event && event.isTrusted === false) {
        activation.automation = true;
    }
}

/**
 * These DOM handlers stay module-local to prevent calls with fabricated trusted event objects.
 * @param {FocusEvent} event
 */
function onFocusIn(event) {
    this.trace('onFocusIn event handler');

    if (STATE_EMPTY !== this._state) {
        this.trace(`skipping focusin event with non-empty state. state=${this._state}`)
        return;
    }

    const pcElement = this._element.querySelector('private-captcha');
    if (pcElement && (event.target == pcElement)) {
        this.trace('skipping focusin event on captcha element')
        return;
    }

    recordActivation(this, event);
    this.init(false /*start*/);
}

function onChecked(event) {
    if (event) {
        event.stopPropagation();
    }

    if (this._userStarted && (STATE_ERROR !== this._state)) {
        this.trace('skipping duplicate onChecked handler')
        return;
    }

    this.trace(`onChecked event handler. state=${this._state}`);
    recordActivation(this, getCheckedEventSource(event));
    this._userStarted = true;

    // always show spinner when user clicked
    this._triggerSolving(STATE_IN_PROGRESS);
}

export class CaptchaWidget {
    /**
     * @param {HTMLElement} element
     * @param {Object} options
     */
    constructor(element, options = {}) {
        activationStates.set(this, {
            automation: false,
            activated: false,
            requiresTrustedActivation: false,
        });
        this._element = element;
        this._puzzle = null;
        this._expiryTimeout = null;
        this._initGeneration = 0;
        this._state = STATE_EMPTY;
        this._lastProgress = null;
        this._solution = null;
        this._userStarted = false; // aka 'user started while we were initializing'
        this._apiTriggered = false; // aka execute() for programmatic triggering
        this._options = {};
        this._errorCode = errors.ERROR_NO_ERROR;
        this._internalError = null;

        this.setOptions(options);

        this._workersPool = new WorkersPool({
            workersReady: this.onWorkersReady.bind(this),
            workerError: this.onWorkerError.bind(this),
            workStarted: this.onWorkStarted.bind(this),
            workCompleted: this.onWorkCompleted.bind(this),
            progress: this.onWorkProgress.bind(this),
        }, this._options.debug);

        const form = findParentFormElement(this._element);
        if (form) {
            // NOTE: this does not work on Safari by (Apple) design if we click a button
            // "passive" - cannot use preventDefault()
            form.addEventListener('focusin', onFocusIn.bind(this), { passive: true });
            this._element.replaceChildren(this._createCaptchaElement());
            this._element.addEventListener('privatecaptcha:checked', onChecked.bind(this));

            if (this._options.storeVariable) {
                this._element[this._options.storeVariable] = this;
            }

            if (DISPLAY_POPUP === this._options.displayMode) {
                const anchor = form.querySelector(".private-captcha-anchor");
                if (anchor) {
                    anchor.style.position = "relative";
                } else {
                    console.warn('[privatecaptcha] cannot find anchor for popup');
                }
            }

            const sitekey = this.checkConfigured();
            if (sitekey && this._options.startMode === 'load') {
                this.init(false);
            }
        } else {
            console.warn('[privatecaptcha] cannot find form element');
        }
    }

    _createCaptchaElement() {
        const captchaEl = document.createElement('private-captcha');
        this._updateCaptchaElement(captchaEl);
        return captchaEl;
    }

    _updateCaptchaElement(captchaEl) {
        captchaEl.setAttribute('lang', this._options.lang);
        captchaEl.setAttribute('data-string-set', this._options.stringSet);
        captchaEl.setAttribute('theme', this._options.theme);
        captchaEl.setAttribute('extra-styles', this._options.styles);

        if (this._options.debug) {
            captchaEl.setAttribute('debug', 'true');
        }

        captchaEl.setAttribute('display-mode', this._options.displayMode);
    }

    /**
     * @param {Object} options
     */
    setOptions(options) {
        this._callerOptions = { ...options };
        const euOnly = this._element.dataset["eu"] || null;
        const defaultEndpoint = euOnly ? PUZZLE_EU_ENDPOINT_URL : PUZZLE_ENDPOINT_URL;

        let defaultField = "private-captcha-solution";
        if (options.hasOwnProperty('compat') && options.compat === RECAPTCHA_COMPAT) {
            defaultField = "g-recaptcha-response";
        }

        let sitekey = "";
        if (options.hasOwnProperty('sitekey')) {
            sitekey = options.sitekey;
        }

        this._options = Object.assign({
            startMode: this._element.dataset["startMode"] || "auto",
            debug: this._element.dataset["debug"],
            fieldName: this._element.dataset["solutionField"] || defaultField,
            puzzleEndpoint: this._element.dataset["puzzleEndpoint"] || defaultEndpoint,
            sitekey: sitekey || this._element.dataset["sitekey"] || "",
            displayMode: this._element.dataset["displayMode"] || "widget",
            lang: this._element.dataset["lang"] || "auto",
            stringSet: this._element.dataset["stringSet"] || "default",
            theme: this._element.dataset["theme"] || "light",
            styles: this._element.dataset["styles"] || "",
            storeVariable: this._element.dataset["storeVariable"] || null,
            customDetectionCallback: this._element.dataset["customDetectionCallback"] || null,
        }, options);
        // Snapshot eligibility so public options mutations cannot disable trust checks.
        activationStates.get(this).requiresTrustedActivation =
            DISPLAY_WIDGET === this._options.displayMode || DISPLAY_POPUP === this._options.displayMode;

        if ('auto' === this._options.lang) {
            let lang = '';
            if (typeof document !== 'undefined' && document.documentElement) {
                lang = document.documentElement.lang;
            }
            if (!lang && typeof navigator !== 'undefined') {
                lang = navigator.language || navigator.userLanguage || '';
            }
            if (typeof lang === 'string' && lang.length >= 2) {
                this._options.lang = lang;
            }
        }
    }

    /**
     * Fetches puzzle from the server and sets up workers.
     * @param {boolean} autoStart
     */
    async init(autoStart) {
        this.trace(`init() was called. state=${this._state}`);

        const sitekey = this.checkConfigured();
        if (!sitekey) { return; }

        if ((STATE_EMPTY !== this._state) && (STATE_ERROR !== this._state)) {
            console.warn(`[privatecaptcha] captcha has already been initialized. state=${this._state}`);
            return;
        }

        const activation = activationStates.get(this);
        // Expiry refreshes continue the original activation; explicit reset/retry starts a new one.
        if (!activation.activated || STATE_ERROR === this._state) {
            activation.activated = true;
            if (document.visibilityState === 'hidden') { activation.automation = true; }
        }

        const generation = ++this._initGeneration;
        this._puzzle = null;
        this._solution = null;
        this._errorCode = errors.ERROR_NO_ERROR;
        this._internalError = null;
        this._notice = null;

        if (this._workersPool) {
            this._workersPool.stop();
            this._workersPool.reset();
        }

        const startWorkers = ('auto' === this._options.startMode) || ('load' === this._options.startMode) || autoStart;

        try {
            this.setState(STATE_LOADING);
            this.setProgressState(STATE_LOADING);
            const customDetection = this._options.customDetectionCallback ? await this._detectCustom() : false;
            // Skip the request if the widget was reset or reinitialized while awaiting detection.
            if (generation !== this._initGeneration || this._state !== STATE_LOADING) { return; }
            this.trace(`fetching puzzle. sitekey=${sitekey}`);
            const puzzleResult = await getPuzzle(this._options.puzzleEndpoint, sitekey, {
                customDetection,
                activationAutomation: activation.automation,
            });
            if (generation !== this._initGeneration || this._state !== STATE_LOADING) { return; }
            this._notice = puzzleResult.notice;
            this._puzzle = new Puzzle(puzzleResult.data);
            if (this._puzzle && this._puzzle.isZero()) { this._errorCode = errors.ERROR_ZERO_PUZZLE; }
            const expirationMillis = this._puzzle.expirationMillis();
            this.trace(`parsed puzzle buffer. isZero=${this._puzzle.isZero()} ttl=${expirationMillis / 1000}`);
            if (this._expiryTimeout) { clearTimeout(this._expiryTimeout); this._expiryTimeout = null; }
            // Only arm the refresh when there is genuinely more than 2*GRACE of perceived life left,
            // so the timer fires at least GRACE before the deadline. Otherwise the perceived TTL is
            // too short (e.g. a clock-skew band just under the TTL) - let the current puzzle be
            // solved instead of looping on expire()->reset()->init() with a tiny refresh delay.
            if (expirationMillis > 2 * PUZZLE_EXPIRATION_GRACE_MILLIS) {
                this._expiryTimeout = setTimeout(() => this.expire(), expirationMillis - PUZZLE_EXPIRATION_GRACE_MILLIS);
            }
            try {
                this._workersPool.init(this._puzzle, startWorkers);
            } catch (error) {
                this._workersPool.onWorkerError(error);
                return;
            }
            this.signalInit();
        } catch (e) {
            if (generation !== this._initGeneration || this._state !== STATE_LOADING) { return; }
            console.error('[privatecaptcha]', e);
            if (this._expiryTimeout) { clearTimeout(this._expiryTimeout); }
            this._errorCode = errors.ERROR_FETCH_PUZZLE;
            this._internalError = e.internalError || e.message;
            this.setState(STATE_ERROR);
            this._solution = null;
            this.ensureNoSolutionField();
            this.setProgressState(STATE_EMPTY);
            this.signalErrored();
        }
    }

    async _detectCustom() {
        let timeout;
        try {
            let callback = this._options.customDetectionCallback;
            if (typeof callback === 'string') {
                callback = window[callback];
            }
            if (typeof callback !== 'function') {
                throw new Error('customDetectionCallback is not a function');
            }
            const result = await Promise.race([
                Promise.resolve().then(() => callback(this)),
                new Promise((_, reject) => {
                    timeout = setTimeout(() => reject(new Error('Custom detection timed out')), CUSTOM_DETECTION_TIMEOUT_MILLIS);
                }),
            ]);
            return !!result;
        } catch (error) {
            console.warn('[privatecaptcha] Error in customDetectionCallback', error);
            return false;
        } finally {
            clearTimeout(timeout);
        }
    }

    /**
     * Ensures that we have a sitekey available (defined or passed through options)
     * @returns {string | null}
     */
    checkConfigured() {
        const sitekey = this._options.sitekey || this._element.dataset["sitekey"];
        if (!sitekey) {
            console.error("[privatecaptcha] sitekey not set on captcha element");
            this._errorCode = errors.ERROR_NOT_CONFIGURED;
            this.setState(STATE_INVALID);
            this.setProgressState(STATE_INVALID);
            return null;
        }

        return sitekey;
    }

    start() {
        if (STATE_READY !== this._state) {
            console.warn(`[privatecaptcha] solving has already been started. state=${this._state}`);
            return;
        }

        this.trace('starting solving captcha');

        try {
            this.setState(STATE_IN_PROGRESS);
            this._workersPool.solve(this._puzzle);
        } catch (e) {
            this._workersPool.onWorkerError(e);
        }
    }

    dispatchEvent(eventName, detail = {}) {
        const event = new CustomEvent(`privatecaptcha:${eventName}`, {
            bubbles: false,
            detail: { widget: this, element: this._element, ...detail }
        });
        this._element.dispatchEvent(event);
    }

    signalEvent(event, callbackName) {
        this.dispatchEvent(event);

        const callback = this._element.dataset[callbackName];
        if (callback) {
            try {
                window[callback](this);
            } catch (e) {
                console.error('[privatecaptcha] Error in callback', event, e);
            }
        }
    }

    signalInit() {
        this.signalEvent('init', 'initCallback');
    }

    signalStarted() {
        this.signalEvent('start', 'startedCallback');
    }

    signalFinished() {
        this.signalEvent('finish', 'finishedCallback');
    }

    signalErrored() {
        this.signalEvent('error', "erroredCallback");
    }

    signalReset() {
        this.signalEvent('reset', 'resetCallback');
    }

    ensureNoSolutionField() {
        const solutionField = this._element.querySelector(`input[name="${this._options.fieldName}"]`);
        if (solutionField) {
            try {
                this._element.removeChild(solutionField);
            } catch (e) {
                console.warn('[privatecaptcha]', e);
            }
        }
    }

    /**
     * Resets widget to a state when `start()` or `execute()` can be called again
     * @param {Object} options
     */
    reset(options = {}) {
        activationStates.get(this).activated = false;
        this._reset(options);
        if (this._options.startMode === 'load') {
            this.init(false);
        }
    }

    _reset(options = {}) {
        this.trace('reset captcha');

        this.ensureNoSolutionField();
        if (this._expiryTimeout) { clearTimeout(this._expiryTimeout); }
        if (this._workersPool) {
            this._workersPool.stop();
            this._workersPool.reset();
        }

        this._puzzle = null;
        this._solution = null;
        this._errorCode = errors.ERROR_NO_ERROR;
        this._internalError = null;
        this._notice = null;
        this.setOptions({ ...this._callerOptions, ...options });
        this.setState(STATE_EMPTY);
        const pcElement = this._element.querySelector('private-captcha');
        if (pcElement) {
            this._updateCaptchaElement(pcElement);
            // propagate the styles
            pcElement.update();
        }
        this.setProgressState(STATE_EMPTY, true /*force refresh*/);
        this._userStarted = false;
        this._apiTriggered = false;

        this.signalReset();
    }

    updateStyles() {
        const newStyles = this._element.dataset["styles"] || "";
        if (newStyles !== this._options.styles) {
            this._options.styles = newStyles;
            const pcElement = this._element.querySelector('private-captcha');
            if (pcElement) {
                pcElement.setAttribute('extra-styles', newStyles);
            }
        }
    }

    expire() {
        this.trace('expire captcha');

        this._reset();
        if (STATE_EMPTY === this._state) { this.init(false); }
    }

    /**
     * @returns {HTMLElement} underlying element where captcha is rendered
     */
    element() {
        return this._element;
    }

    /**
     * @returns {string} value of the puzzle solution that needs to be sent for verification
     */
    solution() {
        return this._solution;
    }

    /**
     * A programmatic way of starting solving the puzzle (as opposed to user input way)
     * @returns {Promise<never>} promise intentionally does not resolve so that the form can be submitted via the callbacks
     */
    execute() {
        if (this._apiTriggered && (STATE_ERROR !== this._state)) {
            this.trace(`skipping duplicate execute event handler`);
            return new Promise(() => { });
        }

        this.trace(`execute event handler. state=${this._state}`);
        this._apiTriggered = true;

        // show spinner when in auto mode
        // For the non-auto retry-from-STATE_ERROR case, init() will synchronously set
        // STATE_LOADING; capture the post-init value rather than the stale pre-init STATE_ERROR.
        let progressState = ('auto' === this._options.startMode)
            ? STATE_IN_PROGRESS
            : (STATE_ERROR === this._state ? STATE_LOADING : this._state);
        this._triggerSolving(progressState);

        return new Promise(() => { });
    }

    _triggerSolving(progressState) {
        let finished = false;

        switch (this._state) {
            case STATE_READY:
                // NOTE: in case of short-circuit (zero/test puzzle), start() can call all callbacks before exit
                this.start();
                break;
            case STATE_EMPTY:
            case STATE_ERROR:
                const autoStart = this._userStarted || this._apiTriggered;
                this.init(autoStart);
                break;
            case STATE_LOADING:
                // this will be handled in onWorkersReady()
                break;
            case STATE_IN_PROGRESS:
                setTimeout(() => this.setProgress(this._lastProgress), 500);
                break;
            case STATE_VERIFIED:
                // happens when we finished verification fully in the background, still should animate "the end"
                progressState = STATE_VERIFIED;
                finished = true;
                break;
            default:
                console.warn(`[privatecaptcha] triggerSolving: unexpected state. state=${this._state}`);
                return;
        }

        if (STATE_ERROR === this._state) { return; }
        this.setProgressState(progressState);
        if (finished) {
            this.saveSolutions();
            this.signalFinished();
        }
    }

    shouldFinalizeWork() {
        return ('load' === this._options.startMode) || this._userStarted || (this._apiTriggered && (
            ('auto' === this._options.startMode) || ('hidden' === this._options.displayMode)
        ));
    }

    /**
     * @param {boolean} autoStart
     */
    onWorkersReady(autoStart) {
        this.trace(`workers are ready. autostart=${autoStart}`);

        this.setState(STATE_READY);
        // if user started we always show "in progress"
        if ('load' === this._options.startMode) {
            this.setProgressState(STATE_IN_PROGRESS);
        } else if (!this._userStarted && !(this._apiTriggered && autoStart)) {
            this.setProgressState(STATE_READY);
        }

        if (autoStart || this._userStarted || this._apiTriggered) {
            this.start();
        }
    }

    /**
     * @param {Error} error
     */
    onWorkerError(error) {
        if (STATE_ERROR === this._state) { return; }
        console.error('[privatecaptcha] error in worker:', error)
        this._errorCode = errors.ERROR_SOLVE_PUZZLE;
        this._internalError = (error == null ? undefined : error.message) ?? String(error);
        if (this._expiryTimeout) { clearTimeout(this._expiryTimeout); this._expiryTimeout = null; }
        this._solution = null;
        this.ensureNoSolutionField();
        this.setState(STATE_ERROR);
        this.setProgressState(STATE_ERROR);
        this.signalErrored();
    }

    onWorkStarted() {
        this.signalStarted();
    }

    onWorkCompleted() {
        this.trace('[privatecaptcha] work completed');

        if (STATE_IN_PROGRESS !== this._state) {
            console.warn(`[privatecaptcha] solving has not been started. state=${this._state}`);
            return;
        }

        this.setState(STATE_VERIFIED);
        const shouldFinalize = this.shouldFinalizeWork();
        if (shouldFinalize) {
            this.setProgressState(STATE_VERIFIED);
        }

        if (shouldFinalize) {
            this.saveSolutions();

            // give time for checkbox animation to complete
            const puzzle = this._puzzle;
            setTimeout(() => {
                if ((STATE_VERIFIED === this._state) && (puzzle === this._puzzle)) {
                    this.signalFinished();
                }
            }, 500);
        }
    }

    /**
     * @param {number} percent
     */
    onWorkProgress(percent) {
        if (STATE_IN_PROGRESS !== this._state) {
            console.warn(`[privatecaptcha] skipping progress update. state=${this._state}`);
            return;
        }

        this.trace(`progress changed. percent=${percent}`);
        this.setProgress(percent);
    }

    saveSolutions() {
        const solutions = this._workersPool.serializeSolutions(this._errorCode);
        const payload = `${solutions}.${this._puzzle ? this._puzzle.rawData : ''}`;

        this.ensureNoSolutionField();

        const input = document.createElement('input');
        input.type = 'hidden';
        input.name = this._options.fieldName;
        input.value = payload;
        this._element.appendChild(input);

        this._solution = payload;

        this.trace(`saved solutions. field=${this._options.fieldName} payload=${payload}`);
    }

    /**
     * Updates the "UI" state of the widget.
     * @param {string} state
     * @param {boolean} forceRefresh
     * @returns {boolean} if changed
     */
    setProgressState(state, forceRefresh = false) {
        // NOTE: hidden display mode is taken care of inside setState() even when (_userStarted == true)
        const canShow = this._userStarted ||
            (DISPLAY_WIDGET === this._options.displayMode) ||
            (this._apiTriggered && (DISPLAY_POPUP === this._options.displayMode));
        const pcElement = this._element.querySelector('private-captcha');
        if (pcElement) {
            pcElement.setError(this._errorCode, this._internalError, this._notice);
            const changed = pcElement.setState(state, canShow);
            if (!changed && forceRefresh) {
                pcElement.render(state, canShow);
            }
            return changed;
        } else {
            console.error('[privatecaptcha] component not found when changing state');
            return false;
        }
    }

    /**
     * Updates the "internal" (actual) state.
     * @param {string} state
     */
    setState(state) {
        this.trace(`change state. old=${this._state} new=${state}`);
        this._state = state;

        if (this._options.debug) {
            const pcElement = this._element.querySelector('private-captcha');
            if (pcElement) {
                pcElement.setDebugText(state, (STATE_ERROR == state));
            }
        }
    }

    /**
     * @param {number} progress
     */
    setProgress(progress) {
        this._lastProgress = progress;
        if ((STATE_IN_PROGRESS === this._state) || (STATE_VERIFIED === this._state)) {
            const pcElement = this._element.querySelector('private-captcha');
            if (pcElement) { pcElement.setProgress(progress); }
            else { console.error('[privatecaptcha] component not found when updating progress'); }
        }
    }

    /**
     * @param {string} str
     */
    trace(str) {
        if (this._options.debug) {
            console.debug('[privatecaptcha]', str)
        }
    }
}
