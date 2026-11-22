import { randomBytes, createHash } from 'node:crypto';

const password = randomBytes(32).toString('base64url');
const hash = createHash('sha256').update(password).digest('hex');
console.log(`Upload password (save in your password manager): ${password}`);
console.log(`UploadPasswordSha256: ${hash}`);
console.log('Only deploy the hash. The password is not saved by this command.');
