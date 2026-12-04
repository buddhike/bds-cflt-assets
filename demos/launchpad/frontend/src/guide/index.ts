// CANONICAL COPY: libs/guide. Each app keeps a copy at frontend/src/guide/.
// Edit it here, then run libs/design/sync.sh. CI fails when a copy differs.

export {startGuide} from './tour';
export {clearSeen, hasSeen, markSeen} from './storage';
export {GUIDE_EVENT, emitGuideEvent} from './events';
export type {EndReason, GuideHandle, GuideOptions, GuideStep, Placement} from './types';
