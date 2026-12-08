import { Request, Response, NextFunction } from "express";
export declare class ApiError extends Error {
    statusCode: number;
    constructor(statusCode: number, message: string);
}
export declare function errorHandler(err: Error, req: Request, res: Response, _next: NextFunction): void;
