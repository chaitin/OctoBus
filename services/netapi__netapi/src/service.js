import { defineService } from '@chaitin-ai/octobus-sdk';
import { handlers } from './netapi.js';
export { handlers } from './netapi.js';
export const service = defineService({ handlers });
